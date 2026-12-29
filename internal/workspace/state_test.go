package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"agent-sandbox/internal/apierr"
)

func TestAgentStateLifecycleAndMergePatch(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	st, err := store.GetState("w")
	if err != nil {
		t.Fatal(err)
	}
	if st.Exists || st.ETag != "" || len(st.State) != 0 {
		t.Fatalf("initial state = %+v", st)
	}

	st, err = store.PutState("w", map[string]any{
		"agent": "test",
		"phase": "planning",
		"step":  0,
		"notes": []any{"start"},
	}, StateWriteOptions{IfNoneMatch: "*"})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || st.ETag == "" || st.State["phase"] != "planning" {
		t.Fatalf("put state = %+v", st)
	}
	etag0 := st.ETag

	// The state document must live inside the workspace so the mount face sees it.
	raw, err := store.Read("w", StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		t.Fatal("state file missing from workspace")
	}

	st, err = store.PatchState("w", map[string]any{
		"phase": "editing",
		"step":  1,
		"extra": map[string]any{"a": 1, "b": 2},
		"notes": []any{"start", "edit"},
	}, StateWriteOptions{IfMatch: etag0})
	if err != nil {
		t.Fatal(err)
	}
	if st.State["phase"] != "editing" || st.State["step"].(float64) != 1 || st.ETag == etag0 {
		t.Fatalf("patched state = %+v", st)
	}
	etag1 := st.ETag

	// Merge patch: nested object merges, null deletes.
	st, err = store.PatchState("w", map[string]any{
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
}

func TestAgentStateConflictAndMountFace(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	st, err := store.PutState("w", map[string]any{"phase": "started"}, StateWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stale := st.ETag

	// A second API writer advances the state.
	if _, err := store.PatchState("w", map[string]any{"external": "writer"}, StateWriteOptions{IfMatch: stale}); err != nil {
		t.Fatal(err)
	}
	// First writer's stale CAS must fail with the current etag.
	_, err = store.PatchState("w", map[string]any{"phase": "done"}, StateWriteOptions{IfMatch: stale})
	var ae *apierr.Error
	if !errors.As(err, &ae) || ae.Status != 409 || ae.Code != "state_conflict" {
		t.Fatalf("stale patch err = %v", err)
	}
	if ae.Details["current_etag"] == "" || ae.Details["current_etag"] == stale {
		t.Fatalf("details = %+v", ae.Details)
	}

	// A guest-like direct write to .agent/state.json changes the etag seen by API.
	ws, _ := store.Get("w")
	if err := os.WriteFile(filepath.Join(ws.Path, StatePath), []byte(`{"phase":"guest-edited"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err = store.GetState("w")
	if err != nil {
		t.Fatal(err)
	}
	if st.State["phase"] != "guest-edited" || st.ETag == stale {
		t.Fatalf("after mount-face edit = %+v", st)
	}
	// Creating over an existing state with If-None-Match: * conflicts.
	_, err = store.PutState("w", map[string]any{"x": 1}, StateWriteOptions{IfNoneMatch: "*"})
	if !errors.As(err, &ae) || ae.Code != "state_conflict" {
		t.Fatalf("create-only err = %v", err)
	}
}

func TestAgentStateConcurrentCAS(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	st, err := store.PutState("w", map[string]any{"counter": 0}, StateWriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, conflict := 0, 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := store.PatchState("w", map[string]any{"winner": i}, StateWriteOptions{IfMatch: st.ETag})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
				return
			}
			var ae *apierr.Error
			if errors.As(err, &ae) && ae.Code == "state_conflict" {
				conflict++
				return
			}
			t.Errorf("unexpected err: %v", err)
		}(i)
	}
	wg.Wait()
	if ok != 1 || conflict != workers-1 {
		t.Fatalf("ok=%d conflict=%d", ok, conflict)
	}
}

func TestWorkspaceTreeDeleteMove(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write("w", "a/b.txt", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write("w", "a/c.txt", []byte("world")); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Tree("w", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, e := range entries {
		paths[e.Path] = e.Type
	}
	if paths["a"] != "dir" || paths["a/b.txt"] != "file" || paths["a/c.txt"] != "file" {
		t.Fatalf("tree = %+v", entries)
	}
	if err := store.Move("w", "a/b.txt", "moved/b.txt", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read("w", "moved/b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := store.Move("w", "moved/b.txt", "a/c.txt", false); err == nil {
		t.Fatal("expected move conflict")
	}
	if err := store.Move("w", "moved/b.txt", "a/c.txt", true); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteFile("w", "a", false); err == nil {
		t.Fatal("expected non-empty dir error")
	}
	if err := store.DeleteFile("w", "a", true); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteFile("w", "", true); err == nil {
		t.Fatal("expected refusing workspace root")
	}
}
