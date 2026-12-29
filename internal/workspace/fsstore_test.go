package workspace

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/fsclient"
	"agent-sandbox/internal/fsclient/fstest"
)

func newFSTestStore(t *testing.T) (*Store, *fstest.FS, string) {
	t.Helper()
	fake := fstest.New()
	srv := httptest.NewServer(fake.Handler())
	t.Cleanup(srv.Close)
	mountRoot := filepath.Join(t.TempDir(), "agentfs")
	return NewFSStore(srv.URL, mountRoot), fake, mountRoot
}

func asAPIError(t *testing.T, err error) *apierr.Error {
	t.Helper()
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apierr.Error, got %T: %v", err, err)
	}
	return ae
}

func TestFSStoreWorkspaceLifecycle(t *testing.T) {
	store, _, mountRoot := newFSTestStore(t)

	ws, err := store.Create("w1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if ws.ID != "w1" || ws.Path != path.Join(mountRoot, "w1") || ws.CreatedAt <= 0 {
		t.Fatalf("ws = %+v", ws)
	}
	// FS mode must never create local workspace directories.
	if _, err := os.Stat(ws.Path); !os.IsNotExist(err) {
		t.Fatalf("local mount dir should not be created by Store: stat err=%v", err)
	}
	if _, err := store.Create("w1"); err == nil {
		t.Fatal("duplicate create should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "workspace_exists" {
		t.Fatalf("dup create err = %+v", ae)
	}
	if _, err := store.Create("bad/id"); err == nil {
		t.Fatal("invalid id should fail")
	} else if ae := asAPIError(t, err); ae.Status != 400 || ae.Code != "invalid_workspace_id" {
		t.Fatalf("invalid id err = %+v", ae)
	}
	got, err := store.Get("w1")
	if err != nil || got.ID != "w1" || got.Path != path.Join(mountRoot, "w1") {
		t.Fatalf("get = %+v err=%v", got, err)
	}
	if _, err := store.Get("nope"); err == nil {
		t.Fatal("missing workspace should fail")
	} else if ae := asAPIError(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("missing ws err = %+v", ae)
	}

	if _, err := store.Write("w1", "keep.txt", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Clone("w1", "w2"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write("w1", "keep.txt", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if data, err := store.Read("w2", "keep.txt"); err != nil || string(data) != "v1" {
		t.Fatalf("clone content = %q err=%v", data, err)
	}
	if data, err := store.Read("w1", "keep.txt"); err != nil || string(data) != "v2" {
		t.Fatalf("source content = %q err=%v", data, err)
	}
	if _, err := store.Clone("w1", "w2"); err == nil {
		t.Fatal("clone onto existing should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "workspace_exists" {
		t.Fatalf("clone conflict err = %+v", ae)
	}

	list := store.List()
	if len(list) != 2 || list[0].ID != "w1" || list[1].ID != "w2" {
		t.Fatalf("list = %+v", list)
	}
	if err := store.Delete("w2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := store.Delete("w2"); err == nil {
		t.Fatal("second delete should fail")
	} else if ae := asAPIError(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("delete missing err = %+v", ae)
	}
	if list := store.List(); len(list) != 1 || list[0].ID != "w1" {
		t.Fatalf("list after delete = %+v", list)
	}
}

func TestFSStoreFilesAndConditionalWrites(t *testing.T) {
	store, _, _ := newFSTestStore(t)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}

	n, etag, err := store.WriteFile("w1", "a/b.txt", []byte("hello"), StateWriteOptions{})
	if err != nil || n != 5 || etag == "" {
		t.Fatalf("write file n=%d etag=%q err=%v", n, etag, err)
	}
	data, readETag, err := store.ReadFile("w1", "a/b.txt")
	if err != nil || string(data) != "hello" || readETag != etag {
		t.Fatalf("read file data=%q etag=%q err=%v", data, readETag, err)
	}
	if data, err := store.Read("w1", "a/b.txt"); err != nil || string(data) != "hello" {
		t.Fatalf("Read = %q err=%v", data, err)
	}
	if _, err := store.Read("w1", "missing.txt"); err == nil {
		t.Fatal("read missing should fail")
	} else if ae := asAPIError(t, err); ae.Status != 404 || ae.Code != "not_found" {
		t.Fatalf("read missing err = %+v", ae)
	}

	// If-None-Match: * on existing file conflicts with current_etag in Details.
	if _, _, err := store.WriteFile("w1", "a/b.txt", []byte("x"), StateWriteOptions{IfNoneMatch: "*"}); err == nil {
		t.Fatal("create-only on existing should fail")
	} else {
		ae := asAPIError(t, err)
		if ae.Status != 409 || ae.Code != "precondition_failed" || ae.Details["current_etag"] != etag {
			t.Fatalf("create-only conflict err = %+v details=%+v", ae, ae.Details)
		}
	}
	// If-None-Match: * on a new file succeeds.
	if _, _, err := store.WriteFile("w1", "new.txt", []byte("n"), StateWriteOptions{IfNoneMatch: "*"}); err != nil {
		t.Fatalf("create-only new file: %v", err)
	}
	// Stale If-Match conflicts; fresh If-Match succeeds and changes the ETag.
	if _, _, err := store.WriteFile("w1", "a/b.txt", []byte("y"), StateWriteOptions{IfMatch: "stale"}); err == nil {
		t.Fatal("stale If-Match should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Details["current_etag"] != etag {
		t.Fatalf("stale If-Match err = %+v details=%+v", ae, ae.Details)
	}
	_, etag2, err := store.WriteFile("w1", "a/b.txt", []byte("hello2"), StateWriteOptions{IfMatch: etag})
	if err != nil || etag2 == etag {
		t.Fatalf("fresh If-Match etag=%q err=%v", etag2, err)
	}

	// ListFiles / Tree mapping.
	if _, err := store.Write("w1", "a/c.txt", []byte("world")); err != nil {
		t.Fatal(err)
	}
	entries, err := store.ListFiles("w1", "a")
	if err != nil || len(entries) != 2 || entries[0].Name != "b.txt" || entries[0].Type != "file" || entries[1].Name != "c.txt" {
		t.Fatalf("list = %+v err=%v", entries, err)
	}
	if _, err := store.ListFiles("w1", "a/b.txt"); err == nil {
		t.Fatal("list on file should fail")
	} else if ae := asAPIError(t, err); ae.Status != 400 || ae.Code != "not_a_dir" {
		t.Fatalf("list on file err = %+v", ae)
	}
	tree, err := store.Tree("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, e := range tree {
		paths[e.Path] = e.Type
	}
	if paths["a"] != "dir" || paths["a/b.txt"] != "file" || paths["a/c.txt"] != "file" || paths["new.txt"] != "file" {
		t.Fatalf("tree = %+v", tree)
	}

	// Move / delete error mapping.
	if err := store.Move("w1", "a/b.txt", "moved/b.txt", false); err != nil {
		t.Fatalf("move: %v", err)
	}
	if data, err := store.Read("w1", "moved/b.txt"); err != nil || string(data) != "hello2" {
		t.Fatalf("moved content = %q err=%v", data, err)
	}
	if err := store.Move("w1", "moved/b.txt", "new.txt", false); err == nil {
		t.Fatal("move without overwrite should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "already_exists" {
		t.Fatalf("move conflict err = %+v", ae)
	}
	if err := store.Move("w1", "moved/b.txt", "new.txt", true); err != nil {
		t.Fatalf("move overwrite: %v", err)
	}
	if err := store.DeleteFile("w1", "a", false); err == nil {
		t.Fatal("non-recursive delete of non-empty dir should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "dir_not_empty" {
		t.Fatalf("dir_not_empty err = %+v", ae)
	}
	if err := store.DeleteFile("w1", "a", true); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	if err := store.DeleteFile("w1", "", true); err == nil {
		t.Fatal("deleting workspace root should fail")
	} else if ae := asAPIError(t, err); ae.Status != 400 || ae.Code != "invalid_path" {
		t.Fatalf("delete root err = %+v", ae)
	}
	if err := store.DeleteFile("w1", "gone.txt", false); err == nil {
		t.Fatal("delete missing should fail")
	} else if ae := asAPIError(t, err); ae.Status != 404 || ae.Code != "not_found" {
		t.Fatalf("delete missing err = %+v", ae)
	}

	// Path validation is pure string based and rejects escapes before any FS call.
	if _, err := store.Read("w1", "../../etc/passwd"); err == nil {
		t.Fatal("escaping path should fail")
	} else if ae := asAPIError(t, err); ae.Status != 400 || ae.Code != "invalid_path" {
		t.Fatalf("escape err = %+v", ae)
	}
	if _, _, err := store.WriteFile("w1", "bad\x00name", []byte("x"), StateWriteOptions{}); err == nil {
		t.Fatal("NUL path should fail")
	} else if ae := asAPIError(t, err); ae.Status != 400 || ae.Code != "invalid_path" {
		t.Fatalf("NUL path err = %+v", ae)
	}
}

func TestFSStoreReadonlyPrefixProtectsAgentState(t *testing.T) {
	store, _, _ := newFSTestStore(t)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutState("w1", map[string]any{"phase": "planning"}, StateWriteOptions{IfNoneMatch: "*"}); err != nil {
		t.Fatal(err)
	}
	// Generic file API cannot overwrite the state document.
	if _, _, err := store.WriteFile("w1", StatePath, []byte(`{"phase":"hacked"}`), StateWriteOptions{}); err == nil {
		t.Fatal("write to .agent/state.json via file API should fail")
	} else if ae := asAPIError(t, err); ae.Status != 403 || ae.Code != "readonly_prefix" {
		t.Fatalf("readonly write err = %+v", ae)
	}
	// Nor delete or move it.
	if err := store.DeleteFile("w1", StatePath, false); err == nil {
		t.Fatal("delete .agent/state.json via file API should fail")
	} else if ae := asAPIError(t, err); ae.Status != 403 || ae.Code != "readonly_prefix" {
		t.Fatalf("readonly delete err = %+v", ae)
	}
	if err := store.Move("w1", StatePath, "state.json", false); err == nil {
		t.Fatal("move .agent/state.json via file API should fail")
	} else if ae := asAPIError(t, err); ae.Status != 403 || ae.Code != "readonly_prefix" {
		t.Fatalf("readonly move err = %+v", ae)
	}
	if err := store.Move("w1", "x.txt", ".agent/state.json", true); err == nil {
		t.Fatal("move into .agent via file API should fail")
	} else if ae := asAPIError(t, err); ae.Status != 403 || ae.Code != "readonly_prefix" {
		t.Fatalf("readonly move-to err = %+v", ae)
	}
	// State is still readable through the state API and the generic read API.
	st, err := store.GetState("w1")
	if err != nil || st.State["phase"] != "planning" {
		t.Fatalf("state = %+v err=%v", st, err)
	}
	data, etag, err := store.ReadFile("w1", StatePath)
	if err != nil || !strings.Contains(string(data), `"planning"`) || etag != st.ETag {
		t.Fatalf("mount-face read data=%q etag=%q st.etag=%q err=%v", data, etag, st.ETag, err)
	}
}

func TestFSStoreStateSemantics(t *testing.T) {
	store, _, _ := newFSTestStore(t)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	st, err := store.GetState("w1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Exists || st.ETag != "" || len(st.State) != 0 {
		t.Fatalf("initial state = %+v", st)
	}

	st, err = store.PutState("w1", map[string]any{
		"agent": "test",
		"phase": "planning",
		"step":  0,
		"notes": []any{"start"},
	}, StateWriteOptions{IfNoneMatch: "*"})
	if err != nil {
		t.Fatalf("put state: %v", err)
	}
	if !st.Exists || st.ETag == "" || st.State["phase"] != "planning" {
		t.Fatalf("put state = %+v", st)
	}
	etag0 := st.ETag

	if _, err := store.PutState("w1", map[string]any{"x": 1}, StateWriteOptions{IfNoneMatch: "*"}); err == nil {
		t.Fatal("create-only put on existing state should conflict")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "state_conflict" || ae.Details["current_etag"] != etag0 {
		t.Fatalf("create-only conflict err = %+v details=%+v", ae, ae.Details)
	}

	st, err = store.PatchState("w1", map[string]any{
		"phase": "editing",
		"step":  1,
		"extra": map[string]any{"a": 1, "b": 2},
	}, StateWriteOptions{IfMatch: etag0})
	if err != nil {
		t.Fatal(err)
	}
	if st.State["phase"] != "editing" || st.State["step"].(float64) != 1 || st.ETag == etag0 {
		t.Fatalf("patched state = %+v", st)
	}
	etag1 := st.ETag

	// Merge patch: nested object merges, null deletes.
	st, err = store.PatchState("w1", map[string]any{
		"extra": map[string]any{"b": nil, "c": 3},
		"step":  nil,
	}, StateWriteOptions{IfMatch: etag1})
	if err != nil {
		t.Fatal(err)
	}
	extra := st.State["extra"].(map[string]any)
	if extra["a"].(float64) != 1 || extra["c"].(float64) != 3 {
		t.Fatalf("extra = %+v", extra)
	}
	if _, ok := extra["b"]; ok {
		t.Fatalf("b should be deleted: %+v", extra)
	}
	if _, ok := st.State["step"]; ok {
		t.Fatalf("step should be deleted: %+v", st.State)
	}
	etag2 := st.ETag

	// Stale ETag conflicts with the current etag.
	_, err = store.PatchState("w1", map[string]any{"phase": "done"}, StateWriteOptions{IfMatch: etag0})
	if err == nil {
		t.Fatal("stale patch should conflict")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "state_conflict" || ae.Details["current_etag"] != etag2 {
		t.Fatalf("stale patch err = %+v details=%+v", ae, ae.Details)
	}

	got, err := store.GetState("w1")
	if err != nil || !got.Exists || got.ETag != etag2 || got.State["phase"] != "editing" {
		t.Fatalf("final state = %+v err=%v", got, err)
	}
	// Missing workspace state is an error.
	if _, err := store.GetState("missing"); err == nil {
		t.Fatal("state of missing workspace should fail")
	} else if ae := asAPIError(t, err); ae.Status != 404 || ae.Code != "workspace_not_found" {
		t.Fatalf("missing ws state err = %+v", ae)
	}
}

func TestFSStoreUnavailableTimeoutAndErrorMapping(t *testing.T) {
	// Closed server -> 503 fs_unavailable on every method that talks to FS.
	srv := httptest.NewServer(fstest.New().Handler())
	url := srv.URL
	srv.Close()
	store := NewFSStore(url, "")
	if _, err := store.Create("w1"); err == nil {
		t.Fatal("create on closed FS should fail")
	} else if ae := asAPIError(t, err); ae.Status != 503 || ae.Code != "fs_unavailable" {
		t.Fatalf("create err = %+v", ae)
	}
	if _, err := store.Get("w1"); err == nil {
		t.Fatal("get on closed FS should fail")
	} else if ae := asAPIError(t, err); ae.Status != 503 || ae.Code != "fs_unavailable" {
		t.Fatalf("get err = %+v", ae)
	}
	if _, err := store.Read("w1", "a"); err == nil {
		t.Fatal("read on closed FS should fail")
	} else if ae := asAPIError(t, err); ae.Status != 503 || ae.Code != "fs_unavailable" {
		t.Fatalf("read err = %+v", ae)
	}
	if list := store.List(); list == nil || len(list) != 0 {
		t.Fatalf("list on closed FS should be empty, got %+v", list)
	}

	// Slow FS: the client timeout bounds the call.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"entries":[]}`))
	}))
	defer slow.Close()
	c := fsclient.New(slow.URL)
	c.Timeout = 120 * time.Millisecond
	slowStore := NewFSStoreWithClient(c, "")
	start := time.Now()
	_, err := slowStore.ListFiles("w1", "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("slow FS should time out")
	} else if ae := asAPIError(t, err); ae.Status != 503 || ae.Code != "fs_unavailable" {
		t.Fatalf("timeout err = %+v", ae)
	}
	if elapsed > time.Second {
		t.Fatalf("slow call took %v, expected ~120ms", elapsed)
	}

	// FS 500 -> error passed through with its status.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":"boom","code":"internal_error"}`))
	}))
	defer broken.Close()
	brokenStore := NewFSStore(broken.URL, "")
	if _, err := brokenStore.ListFiles("w1", ""); err == nil {
		t.Fatal("broken FS should fail")
	} else if ae := asAPIError(t, err); ae.Status != 500 || ae.Code != "internal_error" {
		t.Fatalf("broken err = %+v", ae)
	}
}

func TestLocalWriteFileConditionalParity(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	// If-None-Match: * creates a new file.
	_, etag, err := store.WriteFile("w", "a.txt", []byte("one"), StateWriteOptions{IfNoneMatch: "*"})
	if err != nil || etag == "" {
		t.Fatalf("create-only local write etag=%q err=%v", etag, err)
	}
	// Second create-only conflicts with current_etag in Details.
	if _, _, err := store.WriteFile("w", "a.txt", []byte("two"), StateWriteOptions{IfNoneMatch: "*"}); err == nil {
		t.Fatal("create-only on existing local file should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Code != "precondition_failed" || ae.Details["current_etag"] != etag {
		t.Fatalf("local conflict err = %+v details=%+v", ae, ae.Details)
	}
	// If-Match with the current etag succeeds and produces a new etag.
	_, etag2, err := store.WriteFile("w", "a.txt", []byte("two"), StateWriteOptions{IfMatch: etag})
	if err != nil || etag2 == etag {
		t.Fatalf("conditional local write etag=%q err=%v", etag2, err)
	}
	// Stale If-Match conflicts.
	if _, _, err := store.WriteFile("w", "a.txt", []byte("three"), StateWriteOptions{IfMatch: etag}); err == nil {
		t.Fatal("stale local If-Match should fail")
	} else if ae := asAPIError(t, err); ae.Status != 409 || ae.Details["current_etag"] != etag2 {
		t.Fatalf("stale local err = %+v details=%+v", ae, ae.Details)
	}
	// Plain Write keeps working without preconditions.
	if _, err := store.Write("w", "a.txt", []byte("four")); err != nil {
		t.Fatalf("plain write: %v", err)
	}
	if data, _, err := store.ReadFile("w", "a.txt"); err != nil || string(data) != "four" {
		t.Fatalf("read = %q err=%v", data, err)
	}
}
