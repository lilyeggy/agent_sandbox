package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agent-sandbox/internal/apierr"
)

// StatePath is the agent state document inside every workspace. It lives in
// the workspace itself so the API face and the sandbox mount face see the same
// state: /workspace/.agent/state.json inside a compute instance.
const StatePath = ".agent/state.json"

type AgentState struct {
	Workspace string         `json:"workspace"`
	Path      string         `json:"path"`
	Exists    bool           `json:"exists"`
	ETag      string         `json:"etag"`
	UpdatedAt float64        `json:"updated_at"`
	State     map[string]any `json:"state"`
}

type StateWriteOptions struct {
	IfMatch     string
	IfNoneMatch string
}

func etagHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func normalizeETag(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "W/")
	v = strings.TrimPrefix(v, "w/")
	v = strings.Trim(v, `"`)
	return v
}

func stateConflict(current string) error {
	return &apierr.Error{
		Status:  409,
		Code:    "state_conflict",
		Message: "agent state changed since it was read",
		Details: map[string]any{"current_etag": current},
	}
}

func (s *Store) readState(id string) (AgentState, error) {
	ws, err := s.Get(id)
	if err != nil {
		return AgentState{}, err
	}
	target, err := s.resolve(ws, StatePath)
	if err != nil {
		return AgentState{}, err
	}
	info, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return AgentState{
				Workspace: id,
				Path:      StatePath,
				Exists:    false,
				State:     map[string]any{},
			}, nil
		}
		return AgentState{}, err
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return AgentState{}, err
	}
	state := map[string]any{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &state); err != nil || state == nil {
			return AgentState{}, &apierr.Error{
				Status:  500,
				Code:    "state_corrupt",
				Message: "agent state is not a JSON object",
			}
		}
	}
	return AgentState{
		Workspace: id,
		Path:      StatePath,
		Exists:    true,
		ETag:      etagHex(data),
		UpdatedAt: float64(info.ModTime().UnixNano()) / 1e9,
		State:     state,
	}, nil
}

// GetState returns the agent state document, or an empty non-existent state.
func (s *Store) GetState(id string) (AgentState, error) {
	if s.fs != nil {
		return s.getFSState(id)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.readState(id)
}

// getFSState reads the state document through the FS API. A missing state
// document (no ETag) maps to Exists=false / empty State, matching readState.
func (s *Store) getFSState(id string) (AgentState, error) {
	data, etag, err := s.fs.GetState(context.Background(), id)
	if err != nil {
		return AgentState{}, err
	}
	st := AgentState{
		Workspace: id,
		Path:      StatePath,
		State:     map[string]any{},
	}
	if etag == "" {
		return st, nil
	}
	st.Exists = true
	st.ETag = etag
	st.UpdatedAt = float64(time.Now().UnixNano()) / 1e9
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &st.State); err != nil || st.State == nil {
			return AgentState{}, &apierr.Error{
				Status:  500,
				Code:    "state_corrupt",
				Message: "agent state is not a JSON object",
			}
		}
	}
	return st, nil
}

func (s *Store) putFSState(id string, obj map[string]any, opts StateWriteOptions, patch bool) (AgentState, error) {
	if obj == nil {
		obj = map[string]any{}
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return AgentState{}, apierr.Newf(400, "bad_request", "state is not JSON serializable: %v", err)
	}
	var (
		data []byte
		etag string
	)
	if patch {
		data, etag, err = s.fs.PatchState(context.Background(), id, body, opts.IfMatch, opts.IfNoneMatch)
	} else {
		data, etag, err = s.fs.PutState(context.Background(), id, body, opts.IfMatch, opts.IfNoneMatch)
	}
	if err != nil {
		return AgentState{}, err
	}
	st := AgentState{
		Workspace: id,
		Path:      StatePath,
		Exists:    true,
		ETag:      etag,
		UpdatedAt: float64(time.Now().UnixNano()) / 1e9,
		State:     map[string]any{},
	}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &st.State); err != nil || st.State == nil {
			return AgentState{}, &apierr.Error{
				Status:  500,
				Code:    "state_corrupt",
				Message: "agent state is not a JSON object",
			}
		}
	}
	return st, nil
}

func checkStateConditions(cur AgentState, opts StateWriteOptions) error {
	if opts.IfMatch != "" {
		if !cur.Exists {
			return stateConflict("")
		}
		if opts.IfMatch != "*" && normalizeETag(opts.IfMatch) != cur.ETag {
			return stateConflict(cur.ETag)
		}
	}
	if opts.IfNoneMatch != "" {
		if opts.IfNoneMatch == "*" {
			if cur.Exists {
				return stateConflict(cur.ETag)
			}
		} else if cur.Exists && normalizeETag(opts.IfNoneMatch) == cur.ETag {
			return stateConflict(cur.ETag)
		}
	}
	return nil
}

func (s *Store) putStateLocked(id string, state map[string]any, opts StateWriteOptions) (AgentState, error) {
	if state == nil {
		state = map[string]any{}
	}
	cur, err := s.readState(id)
	if err != nil {
		return AgentState{}, err
	}
	if err := checkStateConditions(cur, opts); err != nil {
		return AgentState{}, err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return AgentState{}, apierr.Newf(400, "bad_request", "state is not JSON serializable: %v", err)
	}
	if _, err := s.Write(id, StatePath, data); err != nil {
		return AgentState{}, err
	}
	return s.readState(id)
}

// PutState replaces the whole agent state document with optional CAS headers.
func (s *Store) PutState(id string, state map[string]any, opts StateWriteOptions) (AgentState, error) {
	if s.fs != nil {
		return s.putFSState(id, state, opts, false)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.putStateLocked(id, state, opts)
}

func mergePatch(target, patch map[string]any) map[string]any {
	out := make(map[string]any, len(target)+len(patch))
	for k, v := range target {
		if m, ok := v.(map[string]any); ok {
			out[k] = mergePatch(m, map[string]any{})
		} else {
			out[k] = v
		}
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
			continue
		}
		if pm, ok := v.(map[string]any); ok {
			if tm, ok := out[k].(map[string]any); ok {
				out[k] = mergePatch(tm, pm)
			} else {
				out[k] = mergePatch(map[string]any{}, pm)
			}
			continue
		}
		out[k] = v
	}
	return out
}

// PatchState applies an RFC 7396 JSON merge-patch to the state document.
func (s *Store) PatchState(id string, patch map[string]any, opts StateWriteOptions) (AgentState, error) {
	if s.fs != nil {
		return s.putFSState(id, patch, opts, true)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	cur, err := s.readState(id)
	if err != nil {
		return AgentState{}, err
	}
	if err := checkStateConditions(cur, opts); err != nil {
		return AgentState{}, err
	}
	if patch == nil {
		patch = map[string]any{}
	}
	merged := mergePatch(cur.State, patch)
	return s.putStateLocked(id, merged, opts)
}

type TreeEntry struct {
	Path  string  `json:"path"`
	Name  string  `json:"name"`
	Type  string  `json:"type"`
	Size  int64   `json:"size"`
	Mtime float64 `json:"mtime"`
}

// Tree lists a workspace subtree recursively (without following symlinks).
func (s *Store) Tree(id, rel string) ([]TreeEntry, error) {
	if s.fs != nil {
		if err := validateFSRel(rel); err != nil {
			return nil, err
		}
		entries, err := s.fs.Tree(context.Background(), id, rel)
		if err != nil {
			return nil, err
		}
		out := make([]TreeEntry, 0, len(entries))
		for _, e := range entries {
			out = append(out, TreeEntry{
				Path:  e.Path,
				Name:  e.Name,
				Type:  e.Type,
				Size:  e.Size,
				Mtime: float64(e.Mtime),
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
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
	var out []TreeEntry
	err = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == target {
			return nil
		}
		r, err := filepath.Rel(target, p)
		if err != nil {
			return err
		}
		typ := "file"
		var size int64
		var mtime float64
		if d.Type()&os.ModeSymlink != 0 {
			typ = "symlink"
			if fi, err := d.Info(); err == nil {
				mtime = float64(fi.ModTime().UnixNano()) / 1e9
			}
		} else if fi, err := d.Info(); err == nil {
			if fi.IsDir() {
				typ = "dir"
			}
			size = fi.Size()
			mtime = float64(fi.ModTime().UnixNano()) / 1e9
		}
		out = append(out, TreeEntry{
			Path:  filepath.ToSlash(r),
			Name:  d.Name(),
			Type:  typ,
			Size:  size,
			Mtime: mtime,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// DeleteFile removes a file or directory inside the workspace.
func (s *Store) DeleteFile(id, rel string, recursive bool) error {
	if s.fs != nil {
		if err := validateFSRel(rel); err != nil {
			return err
		}
		return s.fs.Delete(context.Background(), id, rel, recursive)
	}
	ws, err := s.Get(id)
	if err != nil {
		return err
	}
	target, err := s.resolve(ws, rel)
	if err != nil {
		return err
	}
	base, err := filepath.EvalSymlinks(ws.Path)
	if err != nil {
		base = ws.Path
	}
	if filepath.Clean(target) == filepath.Clean(base) {
		return apierr.New(400, "bad_request", "refusing to delete workspace root")
	}
	info, err := os.Lstat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return apierr.Newf(404, "not_found", "path not found: %s", rel)
		}
		return err
	}
	if info.IsDir() {
		if !recursive {
			if err := os.Remove(target); err != nil {
				return apierr.Newf(409, "not_empty", "directory not empty: %s", rel)
			}
			return nil
		}
		return os.RemoveAll(target)
	}
	return os.Remove(target)
}

// Move renames a file or directory inside the workspace.
func (s *Store) Move(id, from, to string, overwrite bool) error {
	if s.fs != nil {
		if err := validateFSRel(from); err != nil {
			return err
		}
		if err := validateFSRel(to); err != nil {
			return err
		}
		return s.fs.Move(context.Background(), id, from, to, overwrite)
	}
	ws, err := s.Get(id)
	if err != nil {
		return err
	}
	src, err := s.resolve(ws, from)
	if err != nil {
		return err
	}
	dst, err := s.resolve(ws, to)
	if err != nil {
		return err
	}
	base, err := filepath.EvalSymlinks(ws.Path)
	if err != nil {
		base = ws.Path
	}
	if filepath.Clean(src) == filepath.Clean(base) || filepath.Clean(dst) == filepath.Clean(base) {
		return apierr.New(400, "bad_request", "refusing to move workspace root")
	}
	if _, err := os.Lstat(src); err != nil {
		if os.IsNotExist(err) {
			return apierr.Newf(404, "not_found", "path not found: %s", from)
		}
		return err
	}
	if !overwrite {
		if _, err := os.Lstat(dst); err == nil {
			return apierr.Newf(409, "exists", "destination already exists: %s", to)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}
