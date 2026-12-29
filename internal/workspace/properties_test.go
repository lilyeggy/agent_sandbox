package workspace

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"agent-sandbox/internal/proptest"
)

func newPropertyStore(t *testing.T) (*Store, *Workspace, string) {
	t.Helper()
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := store.Create("w")
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(ws.Path)
	if err != nil {
		t.Fatal(err)
	}
	return store, ws, base
}

func inside(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func TestPropertyResolvedPathsStayInsideWorkspace(t *testing.T) {
	store, ws, base := newPropertyStore(t)
	tokens := []string{"a", "b", "c", "..", ".", "x.txt", "", "d"}
	proptest.Check(t, "path-containment", 400, func(r *rand.Rand) string {
		n := 1 + r.Intn(6)
		parts := make([]string, n)
		for i := range parts {
			parts[i] = tokens[r.Intn(len(tokens))]
		}
		rel := strings.Join(parts, "/")
		if r.Intn(4) == 0 {
			rel = "/" + rel
		}
		if r.Intn(3) == 0 {
			rel = "../" + rel
		}
		return rel
	}, func(rel string) error {
		p, err := store.resolve(ws, rel)
		if err == nil && !inside(base, p) {
			return proptest.Errorf("resolve(%q) = %q escaped base %q", rel, p, base)
		}
		_, werr := store.Write("w", rel, []byte("x"))
		if werr == nil {
			p2, rerr := store.resolve(ws, rel)
			if rerr != nil || !inside(base, p2) {
				return proptest.Errorf("write(%q) succeeded but path=%q err=%v is outside base %q", rel, p2, rerr, base)
			}
		}
		return nil
	})
}

type safeCase struct {
	rel     string
	payload []byte
}

func TestPropertySafePathRoundTrip(t *testing.T) {
	store, ws, base := newPropertyStore(t)
	dirs := []string{"a", "b", "c", "dir", "n1"}
	files := []string{"file.txt", "x-y_z", "notes.json"}
	proptest.Check(t, "safe-roundtrip", 150, func(r *rand.Rand) safeCase {
		parts := make([]string, 0, 4)
		for i := 0; i < r.Intn(3); i++ {
			parts = append(parts, dirs[r.Intn(len(dirs))])
		}
		parts = append(parts, files[r.Intn(len(files))])
		payload := make([]byte, r.Intn(512))
		r.Read(payload)
		return safeCase{rel: strings.Join(parts, "/"), payload: payload}
	}, func(in safeCase) error {
		p, err := store.resolve(ws, in.rel)
		if err != nil {
			return proptest.Errorf("resolve(%q): %v", in.rel, err)
		}
		if !inside(base, p) {
			return proptest.Errorf("resolve(%q) = %q outside %q", in.rel, p, base)
		}
		if _, err := store.Write("w", in.rel, in.payload); err != nil {
			return proptest.Errorf("write(%q): %v", in.rel, err)
		}
		got, err := store.Read("w", in.rel)
		if err != nil {
			return proptest.Errorf("read(%q): %v", in.rel, err)
		}
		if !bytes.Equal(got, in.payload) {
			return proptest.Errorf("roundtrip mismatch for %q: got %d bytes want %d", in.rel, len(got), len(in.payload))
		}
		return nil
	})
}

func TestPropertySymlinkEscapeRejected(t *testing.T) {
	store, ws, base := newPropertyStore(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws.Path, "link")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := os.Mkdir(filepath.Join(ws.Path, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(ws.Path, "inlink")); err != nil {
		t.Fatal(err)
	}
	suffixes := []string{"", "file.txt", "newdir/file.txt", "a/b/c.txt"}
	proptest.Check(t, "symlink-escape", 80, func(r *rand.Rand) string {
		s := suffixes[r.Intn(len(suffixes))]
		if s == "" {
			return "link"
		}
		return "link/" + s
	}, func(rel string) error {
		if _, err := store.resolve(ws, rel); err == nil {
			return proptest.Errorf("resolve(%q) accepted symlink escape", rel)
		}
		if _, err := store.Write("w", rel, []byte("escape")); err == nil {
			return proptest.Errorf("write(%q) accepted symlink escape", rel)
		}
		if _, err := store.Read("w", rel); err == nil {
			return proptest.Errorf("read(%q) accepted symlink escape", rel)
		}
		if _, err := store.ListFiles("w", rel); err == nil {
			return proptest.Errorf("list(%q) accepted symlink escape", rel)
		}
		entries, _ := os.ReadDir(outside)
		if len(entries) != 0 {
			return proptest.Errorf("write through symlink created outside entries: %v", entries)
		}
		return nil
	})
	proptest.Check(t, "symlink-inside-allowed", 40, func(r *rand.Rand) string {
		s := suffixes[1+r.Intn(len(suffixes)-1)]
		return "inlink/" + s
	}, func(rel string) error {
		p, err := store.resolve(ws, rel)
		if err != nil {
			return proptest.Errorf("resolve(%q): %v", rel, err)
		}
		if !inside(base, p) {
			return proptest.Errorf("resolve(%q) = %q outside %q", rel, p, base)
		}
		if _, err := store.Write("w", rel, []byte("ok")); err != nil {
			return proptest.Errorf("write(%q): %v", rel, err)
		}
		got, err := store.Read("w", rel)
		if err != nil || string(got) != "ok" {
			return proptest.Errorf("read(%q) = %q, %v", rel, got, err)
		}
		return nil
	})
}

func TestPropertyConcurrentWritesAreAtomic(t *testing.T) {
	proptest.Check(t, "concurrent-writes", 25, func(r *rand.Rand) int {
		return 2 + r.Intn(7)
	}, func(n int) error {
		store, err := NewStore(t.TempDir())
		if err != nil {
			return err
		}
		id := fmt.Sprintf("w%d", n)
		if _, err := store.Create(id); err != nil {
			return err
		}
		payloads := make([][]byte, n)
		for i := range payloads {
			payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 256+i*137)
		}
		errs := make(chan error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if _, err := store.Write(id, "same.bin", payloads[i]); err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			return proptest.Errorf("concurrent write failed: %v", err)
		}
		got, err := store.Read(id, "same.bin")
		if err != nil {
			return proptest.Errorf("read final: %v", err)
		}
		found := false
		for _, p := range payloads {
			if bytes.Equal(got, p) {
				found = true
				break
			}
		}
		if !found {
			return proptest.Errorf("final file is a torn write: len=%d", len(got))
		}
		entries, err := os.ReadDir(filepath.Join(store.Root(), "workspaces", id))
		if err != nil {
			return err
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tmp") {
				return proptest.Errorf("leftover temp file: %s", e.Name())
			}
		}
		return nil
	})
}

func TestPropertyCloneDoesNotCopySymlinkTargets(t *testing.T) {
	proptest.Check(t, "clone-no-symlink-leak", 20, func(r *rand.Rand) []byte {
		b := make([]byte, r.Intn(128))
		r.Read(b)
		return b
	}, func(content []byte) error {
		store, err := NewStore(t.TempDir())
		if err != nil {
			return err
		}
		if _, err := store.Create("src"); err != nil {
			return err
		}
		if _, err := store.Write("src", "ok.txt", content); err != nil {
			return err
		}
		outside := t.TempDir()
		secret := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(secret, []byte("TOP-SECRET"), 0o600); err != nil {
			return err
		}
		ws, _ := store.Get("src")
		if err := os.Symlink(secret, filepath.Join(ws.Path, "leak.txt")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		if _, err := store.Clone("src", "dst"); err != nil {
			return err
		}
		got, err := store.Read("dst", "ok.txt")
		if err != nil || !bytes.Equal(got, content) {
			return proptest.Errorf("clone regular file mismatch: %q err=%v", got, err)
		}
		if data, err := store.Read("dst", "leak.txt"); err == nil {
			return proptest.Errorf("clone leaked symlink target: %q", data)
		}
		return nil
	})
}
