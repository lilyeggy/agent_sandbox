package workspace

import (
	"context"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/fsclient"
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
	condMu        sync.Mutex

	// External-FS mode. When fs != nil every file/state/clone operation goes
	// through the FS HTTP API and no local disk path is touched; mountRoot is
	// only used to populate Workspace.Path with the host mount source
	// (<mountRoot>/<id>) for diagnostics and compatibility.
	fs        *fsclient.Client
	mountRoot string
}

// NewFSStore returns a Store backed by the external FS HTTP API at baseURL.
// It does not scan or create any local directory. mountRoot is the host
// directory where the FS exposes workspaces (<mountRoot>/<id>).
func NewFSStore(baseURL, mountRoot string) *Store {
	return NewFSStoreWithClient(fsclient.New(baseURL), mountRoot)
}

// NewFSStoreWithClient is NewFSStore with an explicit client (timeouts, tests).
func NewFSStoreWithClient(c *fsclient.Client, mountRoot string) *Store {
	return &Store{
		fs:         c,
		mountRoot:  mountRoot,
		workspaces: map[string]*Workspace{},
	}
}

func (s *Store) isFS() bool { return s.fs != nil }

// IsFS reports whether the store is backed by the external FS HTTP API.
func (s *Store) IsFS() bool { return s.isFS() }

func (s *Store) fsMountPath(id string) string {
	if s.mountRoot == "" {
		return ""
	}
	return path.Join(s.mountRoot, id)
}

func (s *Store) wrapFSWorkspace(info fsclient.WorkspaceInfo) *Workspace {
	return &Workspace{ID: info.ID, Path: s.fsMountPath(info.ID), CreatedAt: info.CreatedAt}
}

// validateFSRel performs pure string path validation for FS mode: it rejects
// NUL bytes and paths that escape the workspace root after cleaning. It never
// touches the local filesystem.
func validateFSRel(rel string) error {
	if strings.ContainsRune(rel, 0) {
		return apierr.Newf(400, "invalid_path", "invalid path: %q", rel)
	}
	clean := path.Clean(strings.TrimPrefix(rel, "/"))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return apierr.Newf(400, "invalid_path", "path escapes workspace: %q", rel)
	}
	return nil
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
	if s.fs != nil {
		if id == "" {
			id = "ws_" + randHex(4)
		}
		info, err := s.fs.CreateWorkspace(context.Background(), id, []string{"/.agent"})
		if err != nil {
			return nil, err
		}
		return s.wrapFSWorkspace(info), nil
	}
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
	if s.fs != nil {
		info, err := s.fs.GetWorkspace(context.Background(), id)
		if err != nil {
			return nil, err
		}
		return s.wrapFSWorkspace(info), nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return nil, apierr.Newf(404, "not_found", "workspace not found: %s", id)
	}
	return ws, nil
}

// BranchExists reports whether branch exists in a workspace. It only queries
// FS metadata; in local mode only "main" exists.
func (s *Store) BranchExists(ctx context.Context, id, branch string) (bool, error) {
	if s.fs == nil {
		return branch == "main", nil
	}
	branches, err := s.fs.ListBranches(ctx, id)
	if err != nil {
		return false, err
	}
	for _, b := range branches {
		if b.Name == branch {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) List() []*Workspace {
	if s.fs != nil {
		infos, err := s.fs.ListWorkspaces(context.Background())
		if err != nil {
			log.Printf("workspace: fs list workspaces failed: %v", err)
			return []*Workspace{}
		}
		out := make([]*Workspace, 0, len(infos))
		for _, info := range infos {
			out = append(out, s.wrapFSWorkspace(info))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out
	}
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
	if s.fs != nil {
		return s.fs.DeleteWorkspace(context.Background(), id)
	}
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
	if s.fs != nil {
		if newID == "" {
			newID = "ws_" + randHex(4)
		}
		info, err := s.fs.CloneWorkspace(context.Background(), id, newID)
		if err != nil {
			return nil, err
		}
		return s.wrapFSWorkspace(info), nil
	}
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

func preconditionFailed(current string) error {
	e := apierr.New(409, "precondition_failed", "file changed since it was read")
	if current != "" {
		e.Details = map[string]any{"current_etag": current}
	}
	return e
}

// Write does an atomic temp-file + rename write; concurrent writers are allowed
// and the last writer wins (conflict merging belongs to the Workspace layer).
func (s *Store) Write(id, rel string, data []byte) (int, error) {
	n, _, err := s.WriteFile(id, rel, data, StateWriteOptions{})
	return n, err
}

// WriteFile writes a whole file and optionally applies If-Match / If-None-Match
// preconditions. It returns the number of bytes written and the new ETag.
// In local mode preconditions are checked under a mutex before the atomic
// write; in FS mode they are forwarded to the FS which evaluates them
// atomically. An empty etag in the result is never returned on success.
func (s *Store) WriteFile(id, rel string, data []byte, opts StateWriteOptions) (int, string, error) {
	if s.fs != nil {
		if err := validateFSRel(rel); err != nil {
			return 0, "", err
		}
		res, err := s.fs.PutFile(context.Background(), id, rel, data, fsclient.PutOptions{
			IfMatch:     opts.IfMatch,
			IfNoneMatch: opts.IfNoneMatch,
		})
		if err != nil {
			return 0, "", err
		}
		etag := res.ETag
		if etag == "" {
			etag = etagHex(data)
		}
		return res.Bytes, etag, nil
	}
	if opts.IfMatch == "" && opts.IfNoneMatch == "" {
		n, err := s.writeLocal(id, rel, data)
		if err != nil {
			return 0, "", err
		}
		return n, etagHex(data), nil
	}
	return s.writeLocalConditional(id, rel, data, opts)
}

func (s *Store) writeLocalConditional(id, rel string, data []byte, opts StateWriteOptions) (int, string, error) {
	s.condMu.Lock()
	defer s.condMu.Unlock()
	ws, err := s.Get(id)
	if err != nil {
		return 0, "", err
	}
	target, err := s.resolve(ws, rel)
	if err != nil {
		return 0, "", err
	}
	exists := false
	curETag := ""
	if info, statErr := os.Stat(target); statErr == nil && !info.IsDir() {
		if old, readErr := os.ReadFile(target); readErr == nil {
			exists = true
			curETag = etagHex(old)
		}
	}
	if opts.IfMatch != "" {
		if !exists || (opts.IfMatch != "*" && normalizeETag(opts.IfMatch) != curETag) {
			return 0, "", preconditionFailed(curETag)
		}
	}
	if opts.IfNoneMatch != "" {
		if opts.IfNoneMatch == "*" {
			if exists {
				return 0, "", preconditionFailed(curETag)
			}
		} else if exists && normalizeETag(opts.IfNoneMatch) == curETag {
			return 0, "", preconditionFailed(curETag)
		}
	}
	n, err := s.writeLocal(id, rel, data)
	if err != nil {
		return 0, "", err
	}
	return n, etagHex(data), nil
}

func (s *Store) writeLocal(id, rel string, data []byte) (int, error) {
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

// ReadFile returns the file bytes and its ETag (SHA-256 of the content in
// local mode, the FS-provided ETag in FS mode).
func (s *Store) ReadFile(id, rel string) ([]byte, string, error) {
	if s.fs != nil {
		if err := validateFSRel(rel); err != nil {
			return nil, "", err
		}
		data, meta, err := s.fs.Read(context.Background(), id, rel)
		if err != nil {
			return nil, "", err
		}
		etag := meta.ETag
		if etag == "" {
			etag = etagHex(data)
		}
		return data, etag, nil
	}
	data, err := s.readLocal(id, rel)
	if err != nil {
		return nil, "", err
	}
	return data, etagHex(data), nil
}

func (s *Store) readLocal(id, rel string) ([]byte, error) {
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

func (s *Store) Read(id, rel string) ([]byte, error) {
	data, _, err := s.ReadFile(id, rel)
	return data, err
}

type FileEntry struct {
	Name  string  `json:"name"`
	Type  string  `json:"type"`
	Size  int64   `json:"size"`
	Mtime float64 `json:"mtime"`
}

func (s *Store) ListFiles(id, rel string) ([]FileEntry, error) {
	if s.fs != nil {
		if err := validateFSRel(rel); err != nil {
			return nil, err
		}
		entries, err := s.fs.List(context.Background(), id, rel)
		if err != nil {
			return nil, err
		}
		out := make([]FileEntry, 0, len(entries))
		for _, e := range entries {
			out = append(out, FileEntry{
				Name:  e.Name,
				Type:  e.Type,
				Size:  e.Size,
				Mtime: float64(e.Mtime),
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out, nil
	}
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
