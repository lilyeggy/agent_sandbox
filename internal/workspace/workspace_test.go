package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWorkspaceLifecycleAndFiles(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := store.Create("w1")
	if err != nil {
		t.Fatal(err)
	}
	if ws.ID != "w1" {
		t.Fatalf("id = %q", ws.ID)
	}
	if _, err := store.Create("w1"); err == nil {
		t.Fatal("expected duplicate create error")
	}
	if n, err := store.Write("w1", "plan.md", []byte("hello")); err != nil || n != 5 {
		t.Fatalf("write: n=%d err=%v", n, err)
	}
	data, err := store.Read("w1", "plan.md")
	if err != nil || string(data) != "hello" {
		t.Fatalf("read: %q err=%v", data, err)
	}
	if _, err := store.Write("w1", "notes/todo.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	entries, err := store.ListFiles("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name] = true
	}
	if !names["plan.md"] || !names["notes"] {
		t.Fatalf("entries = %+v", entries)
	}
	if _, err := store.Write("w1", "../escape.txt", []byte("no")); err == nil {
		t.Fatal("expected path escape error")
	}
	if _, err := store.Clone("w1", "w2"); err != nil {
		t.Fatal(err)
	}
	if data, err := store.Read("w2", "plan.md"); err != nil || string(data) != "hello" {
		t.Fatalf("clone read: %q err=%v", data, err)
	}
	if err := store.Delete("w1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get("w1"); err == nil {
		t.Fatal("expected not found after delete")
	}
}

func TestConcurrentWritesAllowed(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte('a' + i)}, 4096)
			if _, err := store.Write("w", "same.txt", payload); err != nil {
				t.Errorf("write: %v", err)
			}
			if _, err := store.Write("w", filepath.Join("dir", string(rune('a'+i))+".txt"), payload); err != nil {
				t.Errorf("write file: %v", err)
			}
		}(i)
	}
	wg.Wait()
	data, err := store.Read("w", "same.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 4096 {
		t.Fatalf("same.txt len = %d (torn write?)", len(data))
	}
	// no leftover temp files
	entries, _ := os.ReadDir(filepath.Join(root, "workspaces", "w"))
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}
