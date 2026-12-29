package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-sandbox/internal/agent"
	"agent-sandbox/internal/app"
	"agent-sandbox/internal/fsclient/fstest"
	"agent-sandbox/internal/runtime"
)

func newFSHTTPTest(t *testing.T) (*app.App, *httptest.Server, string) {
	t.Helper()
	fake := fstest.New()
	fsSrv := httptest.NewServer(fake.Handler())
	t.Cleanup(fsSrv.Close)
	mountRoot := t.TempDir()
	a, err := app.New(app.Options{
		DataDir:       t.TempDir(),
		Runtime:       runtime.NewLocalRuntime(),
		FSBaseURL:     fsSrv.URL,
		MountRoot:     mountRoot,
		WarmPoolSizes: nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(a))
	t.Cleanup(func() {
		srv.Close()
		a.Close()
	})
	return a, srv, mountRoot
}

func decodeJSONBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode body %q: %v", data, err)
	}
	return out
}

func TestFSHTTPAgentClientFlow(t *testing.T) {
	_, srv, _ := newFSHTTPTest(t)
	c := agent.New(srv.URL)
	ctx := context.Background()

	if err := c.CreateWorkspace(ctx, "w1"); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	// (1) create-only state, then a second create-only must conflict.
	st, err := c.PutState(ctx, "w1", map[string]any{
		"agent": "fs-http", "phase": "planning", "step": 0,
	}, "", "*")
	if err != nil {
		t.Fatalf("put state: %v", err)
	}
	if !st.Exists || st.ETag == "" || st.State["phase"] != "planning" {
		t.Fatalf("put state = %+v", st)
	}
	_, err = c.PutState(ctx, "w1", map[string]any{"phase": "hijack"}, "", "*")
	if !agent.IsConflict(err) {
		t.Fatalf("second create-only put: err=%v want state_conflict", err)
	}
	var apiErr *agent.APIError
	if !errors.As(err, &apiErr) || apiErr.CurrentETag != st.ETag {
		t.Fatalf("conflict current_etag=%q want %q (err=%v)", apiErr.CurrentETag, st.ETag, err)
	}

	// (2) GetState + PatchState with ETag; stale ETag conflicts with latest etag.
	got, err := c.GetState(ctx, "w1")
	if err != nil || got.ETag != st.ETag || got.State["phase"] != "planning" {
		t.Fatalf("get state = %+v err=%v", got, err)
	}
	st2, err := c.PatchState(ctx, "w1", map[string]any{"phase": "editing", "step": 1}, st.ETag)
	if err != nil {
		t.Fatalf("patch state: %v", err)
	}
	if st2.ETag == st.ETag || st2.State["phase"] != "editing" || st2.State["step"].(float64) != 1 {
		t.Fatalf("patched state = %+v", st2)
	}
	_, err = c.PatchState(ctx, "w1", map[string]any{"step": 2}, st.ETag)
	if !agent.IsConflict(err) {
		t.Fatalf("stale patch: err=%v want state_conflict", err)
	}
	if !errors.As(err, &apiErr) || apiErr.CurrentETag != st2.ETag {
		t.Fatalf("stale patch current_etag=%q want %q (err=%v)", apiErr.CurrentETag, st2.ETag, err)
	}

	// (3) WriteFile then ReadFile; read response carries a non-empty ETag header.
	if err := c.WriteFile(ctx, "w1", "plan.md", []byte("fix calc")); err != nil {
		t.Fatalf("write file: %v", err)
	}
	data, err := c.ReadFile(ctx, "w1", "plan.md")
	if err != nil || string(data) != "fix calc" {
		t.Fatalf("read file = %q err=%v", data, err)
	}
	resp, err := http.Get(srv.URL + "/workspaces/w1/files?path=plan.md")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "fix calc" || resp.Header.Get("ETag") == "" {
		t.Fatalf("raw read status=%d body=%q etag=%q", resp.StatusCode, body, resp.Header.Get("ETag"))
	}
	fileETag := resp.Header.Get("ETag")

	// Conditional file write through the HTTP API: stale If-Match -> 409 with
	// top-level current_etag; fresh If-Match -> 200 with etag in JSON + header.
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/workspaces/w1/files?path=plan.md", strings.NewReader("fix calc v2"))
	req.Header.Set("If-Match", "stale-etag")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	conflictBody := decodeJSONBody(t, resp)
	if resp.StatusCode != 409 || conflictBody["code"] != "precondition_failed" || conflictBody["current_etag"] != fileETag {
		t.Fatalf("stale file put status=%d body=%+v want 409 precondition_failed current_etag=%s", resp.StatusCode, conflictBody, fileETag)
	}
	req, _ = http.NewRequest(http.MethodPut, srv.URL+"/workspaces/w1/files?path=plan.md", strings.NewReader("fix calc v2"))
	req.Header.Set("If-Match", fileETag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	okBody := decodeJSONBody(t, resp)
	if resp.StatusCode != 200 || okBody["etag"] == "" || okBody["etag"] == fileETag || resp.Header.Get("ETag") != okBody["etag"] {
		t.Fatalf("fresh file put status=%d body=%+v etagHeader=%q", resp.StatusCode, okBody, resp.Header.Get("ETag"))
	}

	// (4) The generic file API must not be able to overwrite .agent/state.json.
	err = c.WriteFile(ctx, "w1", ".agent/state.json", []byte(`{"phase":"hacked"}`))
	if err == nil {
		t.Fatal("write .agent/state.json via /files should fail")
	}
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || apiErr.Code != "readonly_prefix" {
		t.Fatalf("readonly write err = %#v", err)
	}
	if err := c.DeleteFile(ctx, "w1", ".agent/state.json", false); err == nil {
		t.Fatal("delete .agent/state.json via /files should fail")
	} else if !errors.As(err, &apiErr) || apiErr.Status != 403 || apiErr.Code != "readonly_prefix" {
		t.Fatalf("readonly delete err = %v", err)
	}
	if err := c.MoveFile(ctx, "w1", ".agent/state.json", "state.json", true); err == nil {
		t.Fatal("move .agent/state.json via /move should fail")
	} else if !errors.As(err, &apiErr) || apiErr.Status != 403 || apiErr.Code != "readonly_prefix" {
		t.Fatalf("readonly move err = %v", err)
	}
	still, err := c.GetState(ctx, "w1")
	if err != nil || still.State["phase"] != "editing" {
		t.Fatalf("state changed by readonly attempt: %+v err=%v", still, err)
	}

	// (5) Clone w1 -> w2; modifying w1 does not affect w2.
	resp, err = http.Post(srv.URL+"/workspaces/w1/clone", "application/json", strings.NewReader(`{"id":"w2"}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 201 {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("clone status=%d body=%s", resp.StatusCode, b)
	}
	resp.Body.Close()
	if err := c.WriteFile(ctx, "w1", "only-w1.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadFile(ctx, "w2", "only-w1.txt"); err == nil {
		t.Fatal("w2 should not see files written to w1 after clone")
	}
	if data, err := c.ReadFile(ctx, "w2", "plan.md"); err != nil || string(data) != "fix calc v2" {
		t.Fatalf("w2 cloned plan.md = %q err=%v", data, err)
	}

	// Tree and computes listing keep working through the existing routes.
	tree, err := c.Tree(ctx, "w1", "")
	if err != nil {
		t.Fatalf("tree: %v", err)
	}
	found := map[string]bool{}
	for _, e := range tree {
		found[e.Path] = true
	}
	if !found[".agent/state.json"] || !found["plan.md"] || !found["only-w1.txt"] {
		t.Fatalf("tree missing expected entries: %+v", tree)
	}
	if computes, err := c.ListComputes(ctx); err != nil || len(computes) != 0 {
		t.Fatalf("computes = %+v err=%v", computes, err)
	}

	// ListFiles, conditional GET (304), MoveFile and DeleteFile success paths
	// (the same client methods wsctl's list/state/mv/rm subcommands use).
	entries, err := c.ListFiles(ctx, "w1", "")
	if err != nil {
		t.Fatalf("list files: %v", err)
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name] = true
	}
	if !names["plan.md"] || !names["only-w1.txt"] || !names[".agent"] {
		t.Fatalf("list entries = %+v", entries)
	}
	if _, notModified, err := c.GetStateConditional(ctx, "w1", still.ETag); err != nil || !notModified {
		t.Fatalf("conditional GET with current etag: notModified=%v err=%v", notModified, err)
	}
	if _, notModified, err := c.GetStateConditional(ctx, "w1", "some-other-etag"); err != nil || notModified {
		t.Fatalf("conditional GET with stale etag: notModified=%v err=%v", notModified, err)
	}
	if err := c.MoveFile(ctx, "w1", "only-w1.txt", "renamed.txt", false); err != nil {
		t.Fatalf("move file: %v", err)
	}
	if data, err := c.ReadFile(ctx, "w1", "renamed.txt"); err != nil || string(data) != "x" {
		t.Fatalf("renamed file = %q err=%v", data, err)
	}
	if err := c.DeleteFile(ctx, "w1", "renamed.txt", false); err != nil {
		t.Fatalf("delete file: %v", err)
	}
	if _, err := c.ReadFile(ctx, "w1", "renamed.txt"); err == nil {
		t.Fatal("deleted file should be gone")
	}
}

func TestFSHTTPDeleteWorkspaceInUse(t *testing.T) {
	_, srv, mountRoot := newFSHTTPTest(t)
	c := agent.New(srv.URL)
	ctx := context.Background()
	if err := c.CreateWorkspace(ctx, "w1"); err != nil {
		t.Fatal(err)
	}
	// LocalRuntime runs commands with cwd == mount source; create it so exec works.
	if err := os.MkdirAll(filepath.Join(mountRoot, "w1"), 0o755); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(srv.URL+"/exec", "application/json",
		bytes.NewReader([]byte(`{"workspace":"w1","cmd":"echo hi","keep":true}`)))
	if err != nil {
		t.Fatal(err)
	}
	execBody := decodeJSONBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("exec status=%d body=%+v", resp.StatusCode, execBody)
	}
	computeID, _ := execBody["compute_id"].(string)
	if computeID == "" || execBody["attached"] != true {
		t.Fatalf("exec body = %+v", execBody)
	}

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/workspaces/w1", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := decodeJSONBody(t, resp)
	if resp.StatusCode != 409 || body["code"] != "workspace_in_use" {
		t.Fatalf("delete in-use status=%d body=%+v", resp.StatusCode, body)
	}

	resp, err = http.Post(srv.URL+"/computes/"+computeID+"/detach", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("detach status=%d", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodDelete, srv.URL+"/workspaces/w1", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body = decodeJSONBody(t, resp)
	if resp.StatusCode != 200 || body["deleted"] != "w1" {
		t.Fatalf("delete after detach status=%d body=%+v", resp.StatusCode, body)
	}
}
