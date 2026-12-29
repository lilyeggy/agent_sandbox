package fsclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/fsclient"
	"agent-sandbox/internal/fsclient/fstest"
)

func newClient(t *testing.T) (*fsclient.Client, *fstest.FS) {
	t.Helper()
	fake := fstest.New()
	srv := httptest.NewServer(fake.Handler())
	t.Cleanup(srv.Close)
	return fsclient.New(srv.URL + "/"), fake
}

func asAPIErr(t *testing.T, err error) *apierr.Error {
	t.Helper()
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apierr.Error, got %T: %v", err, err)
	}
	return ae
}

func TestClientWorkspaceAndFileFlow(t *testing.T) {
	c, _ := newClient(t)
	ctx := context.Background()
	if err := c.Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}
	ws, err := c.CreateWorkspace(ctx, "w1", []string{"/.agent"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if ws.ID != "w1" || ws.Generation != 1 || ws.CreatedAt <= 0 {
		t.Fatalf("ws = %+v", ws)
	}
	if _, err := c.CreateWorkspace(ctx, "w1", nil); err == nil {
		t.Fatal("duplicate create should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 409 || ae.Code != "workspace_exists" {
		t.Fatalf("dup create err = %+v", ae)
	}
	if _, err := c.CreateWorkspace(ctx, "bad id", nil); err == nil {
		t.Fatal("invalid id should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 400 || ae.Code != "invalid_workspace_id" {
		t.Fatalf("invalid id err = %+v", ae)
	}
	list, err := c.ListWorkspaces(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "w1" {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if got, err := c.GetWorkspace(ctx, "w1"); err != nil || got.ID != "w1" {
		t.Fatalf("get = %+v err=%v", got, err)
	}
	if _, err := c.GetWorkspace(ctx, "nope"); err == nil {
		t.Fatal("missing workspace should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("missing ws err = %+v", ae)
	}

	// Files: put, read, conditional put, list, tree, move, delete.
	put, err := c.PutFile(ctx, "w1", "a/b.txt", []byte("hello"), fsclient.PutOptions{})
	if err != nil || put.Bytes != 5 || put.ETag == "" || put.Generation != 2 {
		t.Fatalf("put = %+v err=%v", put, err)
	}
	data, meta, err := c.Read(ctx, "w1", "a/b.txt")
	if err != nil || string(data) != "hello" || meta.ETag != put.ETag || meta.Mode != "0644" {
		t.Fatalf("read data=%q meta=%+v err=%v", data, meta, err)
	}
	// If-Match conflict carries current_etag in Details.
	if _, err := c.PutFile(ctx, "w1", "a/b.txt", []byte("x"), fsclient.PutOptions{IfMatch: "stale"}); err == nil {
		t.Fatal("stale If-Match should fail")
	} else {
		ae := asAPIErr(t, err)
		if ae.Status != 409 || ae.Code != "precondition_failed" || ae.Details["current_etag"] != put.ETag {
			t.Fatalf("precondition err = %+v details=%+v", ae, ae.Details)
		}
	}
	put2, err := c.PutFile(ctx, "w1", "a/b.txt", []byte("hello2"), fsclient.PutOptions{IfMatch: put.ETag, Mode: "0755"})
	if err != nil || put2.ETag == put.ETag {
		t.Fatalf("conditional put = %+v err=%v", put2, err)
	}
	_, meta, _ = c.Read(ctx, "w1", "a/b.txt")
	if meta.Mode != "0755" {
		t.Fatalf("mode = %q want 0755", meta.Mode)
	}
	entries, err := c.List(ctx, "w1", "")
	if err != nil || len(entries) != 1 || entries[0].Path != "a" || entries[0].Type != "dir" {
		t.Fatalf("list root = %+v err=%v", entries, err)
	}
	tree, err := c.Tree(ctx, "w1", "")
	if err != nil || len(tree) != 2 || tree[0].Path != "a" || tree[1].Path != "a/b.txt" {
		t.Fatalf("tree = %+v err=%v", tree, err)
	}
	if err := c.Move(ctx, "w1", "a/b.txt", "c.txt", false); err != nil {
		t.Fatalf("move: %v", err)
	}
	if err := c.Move(ctx, "w1", "c.txt", "a", false); err == nil {
		t.Fatal("move onto existing dir without overwrite should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 409 || ae.Code != "already_exists" {
		t.Fatalf("move conflict err = %+v", ae)
	}
	if err := c.Delete(ctx, "w1", "c.txt", false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := c.Delete(ctx, "w1", "", true); err == nil {
		t.Fatal("delete root should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 400 || ae.Code != "invalid_path" {
		t.Fatalf("delete root err = %+v", ae)
	}

	// Readonly prefix blocks generic file/delete/move endpoints.
	if _, err := c.PutFile(ctx, "w1", ".agent/state.json", []byte("{}"), fsclient.PutOptions{}); err == nil {
		t.Fatal("write to readonly prefix should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 403 || ae.Code != "readonly_prefix" {
		t.Fatalf("readonly err = %+v", ae)
	}

	// Clone is independent.
	if _, err := c.PutFile(ctx, "w1", "keep.txt", []byte("v1"), fsclient.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	clone, err := c.CloneWorkspace(ctx, "w1", "w2")
	if err != nil || clone.ID != "w2" || clone.Generation != 1 {
		t.Fatalf("clone = %+v err=%v", clone, err)
	}
	if _, err := c.PutFile(ctx, "w1", "keep.txt", []byte("v2"), fsclient.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	data, _, err = c.Read(ctx, "w2", "keep.txt")
	if err != nil || string(data) != "v1" {
		t.Fatalf("clone content = %q err=%v", data, err)
	}
	if err := c.DeleteWorkspace(ctx, "w2"); err != nil {
		t.Fatalf("delete ws: %v", err)
	}
	if err := c.DeleteWorkspace(ctx, "w2"); err == nil {
		t.Fatal("deleting missing workspace should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("delete missing err = %+v", ae)
	}
}

func TestClientStateETagAndConflicts(t *testing.T) {
	c, _ := newClient(t)
	ctx := context.Background()
	if _, err := c.CreateWorkspace(ctx, "w1", nil); err != nil {
		t.Fatal(err)
	}
	body, etag, err := c.GetState(ctx, "w1")
	if err != nil || etag != "" || string(body) != "{}" {
		t.Fatalf("initial state body=%q etag=%q err=%v", body, etag, err)
	}
	body, etag, err = c.PutState(ctx, "w1", []byte(`{"phase":"planning"}`), "", "*")
	if err != nil || etag == "" || string(body) != `{"phase":"planning"}` {
		t.Fatalf("put state body=%q etag=%q err=%v", body, etag, err)
	}
	etag0 := etag
	_, _, err = c.PutState(ctx, "w1", []byte(`{"phase":"x"}`), "", "*")
	if err == nil {
		t.Fatal("second create-only put should conflict")
	} else {
		ae := asAPIErr(t, err)
		if ae.Status != 409 || ae.Code != "state_conflict" || ae.Details["current_etag"] != etag0 {
			t.Fatalf("conflict err = %+v details=%+v", ae, ae.Details)
		}
	}
	body, etag, err = c.PatchState(ctx, "w1", []byte(`{"step":1}`), etag0, "")
	if err != nil || etag == etag0 || string(body) != `{"phase":"planning","step":1}` {
		t.Fatalf("patch body=%q etag=%q err=%v", body, etag, err)
	}
	_, _, err = c.PatchState(ctx, "w1", []byte(`{"step":2}`), etag0, "")
	if err == nil {
		t.Fatal("stale patch should conflict")
	} else {
		ae := asAPIErr(t, err)
		if ae.Code != "state_conflict" || ae.Details["current_etag"] != etag {
			t.Fatalf("stale patch err = %+v details=%+v", ae, ae.Details)
		}
	}
	// Missing workspace state is an error, not an empty state.
	_, _, err = c.GetState(ctx, "missing")
	if err == nil {
		t.Fatal("missing workspace state should fail")
	} else if ae := asAPIErr(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("missing ws state err = %+v", ae)
	}
}

func TestClientUnavailableAndTimeout(t *testing.T) {
	// Closed server -> 503 fs_unavailable.
	srv := httptest.NewServer(fstest.New().Handler())
	url := srv.URL
	srv.Close()
	c := fsclient.New(url)
	_, err := c.GetWorkspace(context.Background(), "w")
	ae := asAPIErr(t, err)
	if ae.Status != 503 || ae.Code != "fs_unavailable" {
		t.Fatalf("closed server err = %+v", ae)
	}

	// Slow server -> client timeout -> 503 fs_unavailable within the bound.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer slow.Close()
	sc := fsclient.New(slow.URL)
	sc.Timeout = 100 * time.Millisecond
	start := time.Now()
	err = sc.Health(context.Background())
	elapsed := time.Since(start)
	if ae := asAPIErr(t, err); ae.Status != 503 || ae.Code != "fs_unavailable" {
		t.Fatalf("timeout err = %+v", ae)
	}
	if elapsed > time.Second {
		t.Fatalf("timeout took %v, expected ~100ms", elapsed)
	}

	// 500 with FS JSON error -> status/code preserved.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":"boom","code":"internal_error"}`))
	}))
	defer broken.Close()
	bc := fsclient.New(broken.URL)
	err = bc.Health(context.Background())
	if ae := asAPIErr(t, err); ae.Status != 500 || ae.Code != "internal_error" || ae.Message != "boom" {
		t.Fatalf("500 err = %+v", ae)
	}
}
