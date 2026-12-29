package workspace

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-sandbox/internal/apierr"
)

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

type Workspace struct {
	ID        string  `json:"id"`
	Path      string  `json:"-"`
	CreatedAt float64 `json:"created_at"`
}

// Store is a plain-directory workspace store: the API face and the virtiofs
// mount face point at the same directory. There is no exclusive lease; multiple
// computes and API writers may touch the workspace concurrently.
type Store struct {
	root          string
	workspacesDir string
	mu            sync.RWMutex
	workspaces    map[string]*Workspace
	stateMu       sync.Mutex
}

func NewStore(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	s := &Store{
		root:          abs,
		workspacesDir: filepath.Join(abs, "workspaces"),
		workspaces:    map[string]*Workspace{},
	}
	if err := os.MkdirAll(s.workspacesDir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.workspacesDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if !idRe.MatchString(name) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.IsDir() {
			continue
		}
		s.workspaces[name] = &Workspace{
			ID:        name,
			Path:      filepath.Join(s.workspacesDir, name),
			CreatedAt: float64(info.ModTime().UnixNano()) / 1e9,
		}
	}
	return s, nil
}

func (s *Store) Root() string { return s.root }

func within(base, p string) bool {
	return p == base || strings.HasPrefix(p, base+string(os.PathSeparator))
}

func (s *Store) resolve(ws *Workspace, rel string) (string, error) {
	rel = strings.TrimPrefix(rel, "/")
	clean := path.Clean(rel)
	if clean == "." {
		clean = ""
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", apierr.Newf(400, "bad_path", "path escapes workspace: %q", rel)
	}
	base, err := filepath.EvalSymlinks(ws.Path)
	if err != nil {
		base = ws.Path
	}
	target := filepath.Join(base, filepath.FromSlash(clean))

	// Resolve the longest existing prefix of target. Any trailing components
	// do not exist yet (so they cannot be symlinks), but an existing parent
	// may be a symlink that points outside the workspace.
	var suffix []string
	cur := target
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if !within(base, resolved) {
				return "", apierr.Newf(400, "bad_path", "path escapes workspace: %q", rel)
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			if !within(base, resolved) {
				return "", apierr.Newf(400, "bad_path", "path escapes workspace: %q", rel)
			}
			return resolved, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
	if !within(base, target) {
		return "", apierr.Newf(400, "bad_path", "path escapes workspace: %q", rel)
	}
	return target, nil
}

func (s *Store) Create(id string) (*Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		id = "ws_" + randHex(4)
	}
	if !idRe.MatchString(id) {
		return nil, apierr.Newf(400, "workspace_error", "invalid workspace id: %q", id)
	}
	if _, ok := s.workspaces[id]; ok {
		return nil, apierr.Newf(409, "exists", "workspace already exists: %s", id)
	}
	p := filepath.Join(s.workspacesDir, id)
	if _, err := os.Stat(p); err == nil {
		return nil, apierr.Newf(409, "exists", "workspace directory already exists: %s", id)
	}
	if err := os.Mkdir(p, 0o755); err != nil {
		return nil, err
	}
	ws := &Workspace{ID: id, Path: p, CreatedAt: float64(time.Now().UnixNano()) / 1e9}
	s.workspaces[id] = ws
	return ws, nil
}

func (s *Store) Get(id string) (*Workspace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return nil, apierr.Newf(404, "not_found", "workspace not found: %s", id)
	}
	return ws, nil
}

func (s *Store) List() []*Workspace {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Workspace, 0, len(s.workspaces))
	for _, ws := range s.workspaces {
		out = append(out, ws)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	ws, ok := s.workspaces[id]
	if !ok {
		s.mu.Unlock()
		return apierr.Newf(404, "not_found", "workspace not found: %s", id)
	}
	delete(s.workspaces, id)
	s.mu.Unlock()
	return os.RemoveAll(ws.Path)
}

func (s *Store) Clone(id, newID string) (*Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.workspaces[id]
	if !ok {
		return nil, apierr.Newf(404, "not_found", "workspace not found: %s", id)
	}
	if newID == "" {
		newID = "ws_" + randHex(4)
	}
	if !idRe.MatchString(newID) {
		return nil, apierr.Newf(400, "workspace_error", "invalid workspace id: %q", newID)
	}
	if _, ok := s.workspaces[newID]; ok {
		return nil, apierr.Newf(409, "exists", "workspace already exists: %s", newID)
	}
	dst := filepath.Join(s.workspacesDir, newID)
	if err := copyDir(src.Path, dst); err != nil {
		return nil, err
	}
	ws := &Workspace{ID: newID, Path: dst, CreatedAt: float64(time.Now().UnixNano()) / 1e9}
	s.workspaces[newID] = ws
	return ws, nil
}

// Write does an atomic temp-file + rename write; concurrent writers are allowed
// and the last writer wins (conflict merging belongs to the Workspace layer).
func (s *Store) Write(id, rel string, data []byte) (int, error) {
	ws, err := s.Get(id)
	if err != nil {
		return 0, err
	}
	target, err := s.resolve(ws, rel)
	if err != nil {
		return 0, err
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(parent, "."+filepath.Base(target)+".*.tmp")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, target); err != nil {
		return 0, err
	}
	ok = true
	return len(data), nil
}

func (s *Store) Read(id, rel string) ([]byte, error) {
	ws, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	target, err := s.resolve(ws, rel)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		return nil, apierr.Newf(404, "not_found", "file not found: %s", rel)
	}
	return os.ReadFile(target)
}

type FileEntry struct {
	Name  string  `json:"name"`
	Type  string  `json:"type"`
	Size  int64   `json:"size"`
	Mtime float64 `json:"mtime"`
}

func (s *Store) ListFiles(id, rel string) ([]FileEntry, error) {
	ws, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	target, err := s.resolve(ws, rel)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		return nil, apierr.Newf(404, "not_found", "directory not found: %s", rel)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	out := make([]FileEntry, 0, len(entries))
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		typ := "file"
		if fi.IsDir() {
			typ = "dir"
		}
		out = append(out, FileEntry{
			Name:  e.Name(),
			Type:  typ,
			Size:  fi.Size(),
			Mtime: float64(fi.ModTime().UnixNano()) / 1e9,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		sp := filepath.Join(src, e.Name())
		dp := filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := copyDir(sp, dp); err != nil {
				return err
			}
			continue
		}
		// Only copy regular files. Symlinks (and other special entries) are
		// skipped so cloning cannot pull in data from outside the workspace.
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(sp)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dp, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func randHex(n int) string {
	b := make([]byte, n)
	f, err := os.Open("/dev/urandom")
	if err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	defer f.Close()
	_, _ = f.Read(b)
	return fmt.Sprintf("%x", b)
}
