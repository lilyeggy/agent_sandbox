package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newStub(t *testing.T) (*server, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	s := &server{root: root, ws: map[string]*workspace{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(srv.Close)
	return s, srv, root
}

func doReq(t *testing.T, method, url string, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func TestStubContractBasics(t *testing.T) {
	_, srv, root := newStub(t)
	base := srv.URL

	resp, body := doReq(t, "GET", base+"/healthz", "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("healthz: %d %s", resp.StatusCode, body)
	}

	resp, body = doReq(t, "POST", base+"/v1/workspaces", `{"id":"w1","readonly_prefixes":["/.agent"]}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"id":"w1"`) {
		t.Fatalf("create ws: %d %s", resp.StatusCode, body)
	}
	if st, err := os.Stat(filepath.Join(root, "w1")); err != nil || !st.IsDir() {
		t.Fatalf("workspace dir not created: %v", err)
	}
	resp, _ = doReq(t, "POST", base+"/v1/workspaces", `{"id":"w1"}`, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("duplicate create: %d", resp.StatusCode)
	}

	// Put + read file.
	resp, body = doReq(t, "PUT", base+"/v1/workspaces/w1/file?path=dir/plan.md", "hello", nil)
	if resp.StatusCode != 200 || resp.Header.Get("ETag") == "" {
		t.Fatalf("put file: %d %s etag=%q", resp.StatusCode, body, resp.Header.Get("ETag"))
	}
	var put struct {
		ETag string `json:"etag"`
	}
	_ = json.Unmarshal(body, &put)
	resp, body = doReq(t, "GET", base+"/v1/workspaces/w1/read?path=dir/plan.md", "", nil)
	if resp.StatusCode != 200 || string(body) != "hello" || resp.Header.Get("ETag") != put.ETag {
		t.Fatalf("read file: %d %q etag=%q want %q", resp.StatusCode, body, resp.Header.Get("ETag"), put.ETag)
	}
	if resp.Header.Get("X-Mode") != "0644" || resp.Header.Get("X-Mtime") == "" {
		t.Fatalf("read headers: mode=%q mtime=%q", resp.Header.Get("X-Mode"), resp.Header.Get("X-Mtime"))
	}

	// CAS: stale If-Match conflicts with top-level current_etag.
	resp, body = doReq(t, "PUT", base+"/v1/workspaces/w1/file?path=dir/plan.md", "x", map[string]string{"If-Match": "stale"})
	var conflict struct {
		Code        string `json:"code"`
		CurrentETag string `json:"current_etag"`
	}
	_ = json.Unmarshal(body, &conflict)
	if resp.StatusCode != 409 || conflict.Code != "precondition_failed" || conflict.CurrentETag != put.ETag {
		t.Fatalf("stale if-match: %d %s", resp.StatusCode, body)
	}
	resp, _ = doReq(t, "PUT", base+"/v1/workspaces/w1/file?path=dir/plan.md", "hello2", map[string]string{"If-Match": put.ETag})
	if resp.StatusCode != 200 {
		t.Fatalf("fresh if-match: %d", resp.StatusCode)
	}

	// Readonly prefix protects .agent via generic file ops.
	resp, body = doReq(t, "PUT", base+"/v1/workspaces/w1/file?path=.agent/state.json", `{}`, nil)
	if resp.StatusCode != 403 || !strings.Contains(string(body), `"readonly_prefix"`) {
		t.Fatalf("readonly put: %d %s", resp.StatusCode, body)
	}

	// Missing state -> 200 {} without ETag; create-only then conflict.
	resp, body = doReq(t, "GET", base+"/v1/workspaces/w1/state", "", nil)
	if resp.StatusCode != 200 || string(body) != "{}" || resp.Header.Get("ETag") != "" {
		t.Fatalf("missing state: %d %q etag=%q", resp.StatusCode, body, resp.Header.Get("ETag"))
	}
	resp, body = doReq(t, "PUT", base+"/v1/workspaces/w1/state", `{"a":1,"nested":{"x":1}}`, map[string]string{"If-None-Match": "*"})
	if resp.StatusCode != 200 || resp.Header.Get("ETag") == "" {
		t.Fatalf("state create: %d %s", resp.StatusCode, body)
	}
	st1 := resp.Header.Get("ETag")
	resp, body = doReq(t, "PUT", base+"/v1/workspaces/w1/state", `{"a":2}`, map[string]string{"If-None-Match": "*"})
	_ = json.Unmarshal(body, &conflict)
	if resp.StatusCode != 409 || conflict.Code != "state_conflict" || conflict.CurrentETag != st1 {
		t.Fatalf("state conflict: %d %s", resp.StatusCode, body)
	}
	resp, body = doReq(t, "PATCH", base+"/v1/workspaces/w1/state", `{"a":null,"nested":{"y":2}}`, map[string]string{"If-Match": st1})
	if resp.StatusCode != 200 || strings.Contains(string(body), `"a"`) || !strings.Contains(string(body), `"y":2`) {
		t.Fatalf("state patch: %d %s", resp.StatusCode, body)
	}

	// List/tree/move/delete.
	resp, body = doReq(t, "GET", base+"/v1/workspaces/w1/tree?path=", "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"path":"dir/plan.md"`) || !strings.Contains(string(body), `"path":".agent/state.json"`) {
		t.Fatalf("tree: %d %s", resp.StatusCode, body)
	}
	resp, body = doReq(t, "POST", base+"/v1/workspaces/w1/move", `{"from":"dir/plan.md","to":"dir/plan2.md"}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"moved":true`) {
		t.Fatalf("move: %d %s", resp.StatusCode, body)
	}
	resp, _ = doReq(t, "POST", base+"/v1/workspaces/w1/delete", `{"path":"dir"}`, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("non-recursive delete: %d", resp.StatusCode)
	}
	resp, _ = doReq(t, "POST", base+"/v1/workspaces/w1/delete", `{"path":"dir","recursive":true}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("recursive delete: %d", resp.StatusCode)
	}

	// Clone copies files; delete workspace removes the directory.
	resp, body = doReq(t, "POST", base+"/v1/workspaces/w1/clone", `{"id":"w2"}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"id":"w2"`) {
		t.Fatalf("clone: %d %s", resp.StatusCode, body)
	}
	resp, _ = doReq(t, "GET", base+"/v1/workspaces/w2/read?path=.agent/state.json", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("cloned state read: %d", resp.StatusCode)
	}
	resp, body = doReq(t, "GET", base+"/v1/workspaces", "", nil)
	if resp.StatusCode != 200 || !bytes.Contains(body, []byte(`"w2"`)) {
		t.Fatalf("list ws: %d %s", resp.StatusCode, body)
	}
	resp, _ = doReq(t, "DELETE", base+"/v1/workspaces/w1", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete ws: %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "w1")); !os.IsNotExist(err) {
		t.Fatalf("workspace dir still exists: %v", err)
	}
}
