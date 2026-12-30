// Command fsstub is a development/integration-only stand-in for the external
// FS HTTP API v0 (contract endpoints 0-12). Unlike the in-memory fstest
// package, fsstub stores each workspace as a real directory under -root
// (<root>/<ws_id>), so virtiofsd can share it with a microVM and the whole
// sandboxd FS-mode path (HTTP API + virtiofs mount face) can be exercised on a
// KVM host before the real FS service is available.
//
// It is NOT the production FS: workspace metadata (generation, created_at,
// readonly prefixes) lives in memory and is lost on restart, and there is no
// concurrency control beyond a single process-wide mutex.
//
// Usage:
//
//	fsstub -listen 127.0.0.1:8790 -root /run/agentfs
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxFileBody  = 64 << 20
	maxStateBody = 8 << 20
	stateRel     = ".agent/state.json"
)

var idRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

type workspace struct {
	id         string
	generation int64
	createdAt  float64
	readonly   []string
}

type server struct {
	root string
	mu   sync.Mutex
	ws   map[string]*workspace
}

func etagHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeJSON(w http.ResponseWriter, status int, obj any) {
	body, _ := json.Marshal(obj)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "code": code})
}

func writeConflict(w http.ResponseWriter, code, msg, currentETag string, headerETag bool) {
	if headerETag && currentETag != "" {
		w.Header().Set("ETag", currentETag)
	}
	body := map[string]any{"error": msg, "code": code}
	if currentETag != "" {
		body["current_etag"] = currentETag
	}
	writeJSON(w, 409, body)
}

// normPath cleans a workspace-relative path. "" or "." is the root ("").
func normPath(rel string) (string, bool) {
	if strings.ContainsRune(rel, 0) {
		return "", false
	}
	p := path.Clean(strings.TrimPrefix(rel, "/"))
	if p == "." {
		return "", true
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return p, true
}

func normReadonly(prefixes []string) []string {
	out := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		p = strings.Trim(p, "/")
		if p == "" || p == "." {
			continue
		}
		out = append(out, p)
	}
	return out
}

func isReadonly(ws *workspace, p string) bool {
	for _, pre := range ws.readonly {
		if p == pre || strings.HasPrefix(p, pre+"/") {
			return true
		}
	}
	return false
}

func (s *server) wsInfo(ws *workspace) map[string]any {
	return map[string]any{"id": ws.id, "generation": ws.generation, "created_at": ws.createdAt}
}

func (s *server) wsDir(id string) string { return filepath.Join(s.root, id) }

// relToOS joins a normalized slash-separated workspace path onto the workspace
// directory. p must already be validated by normPath.
func (s *server) relToOS(id, p string) string {
	return filepath.Join(s.wsDir(id), filepath.FromSlash(p))
}

func (s *server) lookup(id string) (*workspace, bool) {
	if !idRe.MatchString(id) {
		return nil, false
	}
	ws, ok := s.ws[id]
	return ws, ok
}

func (s *server) scan() error {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !idRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		s.ws[e.Name()] = &workspace{
			id:         e.Name(),
			generation: 1,
			createdAt:  float64(info.ModTime().UnixNano()) / 1e9,
			readonly:   []string{".agent"},
		}
	}
	return nil
}

func (s *server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "v1" || parts[1] != "workspaces" {
		writeErr(w, 404, "not_found", "unknown endpoint")
		return
	}
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodPost:
			s.createWorkspace(w, r)
		case http.MethodGet:
			s.listWorkspaces(w)
		default:
			writeErr(w, 405, "method_not_allowed", "method not allowed")
		}
		return
	}
	id := parts[2]
	if len(parts) == 3 {
		switch r.Method {
		case http.MethodGet:
			s.getWorkspace(w, id)
		case http.MethodDelete:
			s.deleteWorkspace(w, id)
		default:
			writeErr(w, 405, "method_not_allowed", "method not allowed")
		}
		return
	}
	action := parts[3]
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.lookup(id)
	if !ok {
		if !idRe.MatchString(id) {
			writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+id)
		} else {
			writeErr(w, 404, "workspace_not_found", "workspace not found: "+id)
		}
		return
	}
	switch action {
	case "clone":
		s.cloneWorkspace(w, r, ws)
	case "read":
		s.readFile(w, r, ws)
	case "file":
		s.putFile(w, r, ws)
	case "list":
		s.listDir(w, r, ws, false)
	case "tree":
		s.listDir(w, r, ws, true)
	case "delete":
		s.deleteNode(w, r, ws)
	case "move":
		s.moveNode(w, r, ws)
	case "state":
		s.state(w, r, ws)
	default:
		writeErr(w, 404, "not_found", "unknown endpoint")
	}
}

func (s *server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID               string   `json:"id"`
		ReadonlyPrefixes []string `json:"readonly_prefixes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad_request", "invalid JSON body")
		return
	}
	if !idRe.MatchString(req.ID) {
		writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+req.ID)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ws[req.ID]; ok {
		writeErr(w, 409, "workspace_exists", "workspace already exists: "+req.ID)
		return
	}
	dir := s.wsDir(req.ID)
	if _, err := os.Stat(dir); err == nil {
		writeErr(w, 409, "workspace_exists", "workspace directory already exists: "+req.ID)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	ws := &workspace{
		id:         req.ID,
		generation: 1,
		createdAt:  float64(time.Now().UnixNano()) / 1e9,
		readonly:   normReadonly(req.ReadonlyPrefixes),
	}
	s.ws[req.ID] = ws
	writeJSON(w, 200, s.wsInfo(ws))
}

func (s *server) listWorkspaces(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.ws))
	for id := range s.ws {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.wsInfo(s.ws[id]))
	}
	writeJSON(w, 200, map[string]any{"workspaces": out})
}

func (s *server) getWorkspace(w http.ResponseWriter, id string) {
	if !idRe.MatchString(id) {
		writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+id)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.ws[id]
	if !ok {
		writeErr(w, 404, "workspace_not_found", "workspace not found: "+id)
		return
	}
	writeJSON(w, 200, s.wsInfo(ws))
}

func (s *server) deleteWorkspace(w http.ResponseWriter, id string) {
	if !idRe.MatchString(id) {
		writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+id)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ws[id]; !ok {
		writeErr(w, 404, "workspace_not_found", "workspace not found: "+id)
		return
	}
	if err := os.RemoveAll(s.wsDir(id)); err != nil {
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	delete(s.ws, id)
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

func (s *server) cloneWorkspace(w http.ResponseWriter, r *http.Request, src *workspace) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad_request", "invalid JSON body")
		return
	}
	if !idRe.MatchString(req.ID) {
		writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+req.ID)
		return
	}
	if _, ok := s.ws[req.ID]; ok {
		writeErr(w, 409, "workspace_exists", "workspace already exists: "+req.ID)
		return
	}
	dst := s.wsDir(req.ID)
	if err := copyTree(s.wsDir(src.id), dst); err != nil {
		_ = os.RemoveAll(dst)
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	ws := &workspace{
		id:         req.ID,
		generation: 1,
		createdAt:  float64(time.Now().UnixNano()) / 1e9,
		readonly:   append([]string(nil), src.readonly...),
	}
	s.ws[req.ID] = ws
	writeJSON(w, 200, map[string]any{"id": ws.id, "generation": ws.generation})
}

func (s *server) readFile(w http.ResponseWriter, r *http.Request, ws *workspace) {
	p, ok := normPath(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "invalid_path", "invalid path")
		return
	}
	if p == "" {
		writeErr(w, 400, "is_dir", "path is a directory")
		return
	}
	full := s.relToOS(ws.id, p)
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, 404, "not_found", "file not found: "+p)
		} else {
			writeErr(w, 500, "internal_error", err.Error())
		}
		return
	}
	if info.IsDir() {
		writeErr(w, 400, "is_dir", "path is a directory")
		return
	}
	data, err := os.ReadFile(full)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, 404, "not_found", "file not found: "+p)
		} else {
			writeErr(w, 500, "internal_error", err.Error())
		}
		return
	}
	w.Header().Set("ETag", etagHex(data))
	w.Header().Set("X-Mode", fmt.Sprintf("%04o", info.Mode().Perm()))
	w.Header().Set("X-Mtime", strconv.FormatInt(info.ModTime().Unix(), 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

func writeFileAtomic(full string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".fsstub-tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	return os.Rename(name, full)
}

func (s *server) putFile(w http.ResponseWriter, r *http.Request, ws *workspace) {
	p, ok := normPath(r.URL.Query().Get("path"))
	if !ok || p == "" {
		writeErr(w, 400, "invalid_path", "invalid path")
		return
	}
	if isReadonly(ws, p) {
		writeErr(w, 403, "readonly_prefix", "path is under a read-only prefix: "+p)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxFileBody+1))
	if err != nil {
		writeErr(w, 400, "bad_request", err.Error())
		return
	}
	if len(body) > maxFileBody {
		writeErr(w, 413, "too_large", "request body exceeds 64MB")
		return
	}
	full := s.relToOS(ws.id, p)
	info, statErr := os.Stat(full)
	exists := statErr == nil
	if exists && info.IsDir() {
		writeErr(w, 409, "is_dir", "path is a directory: "+p)
		return
	}
	curETag := ""
	if exists {
		cur, err := os.ReadFile(full)
		if err != nil {
			writeErr(w, 500, "internal_error", err.Error())
			return
		}
		curETag = etagHex(cur)
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
		if !exists || (ifMatch != "*" && ifMatch != curETag) {
			writeConflict(w, "precondition_failed", "If-Match condition failed", curETag, exists)
			return
		}
	}
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		if inm == "*" {
			if exists {
				writeConflict(w, "precondition_failed", "If-None-Match: * condition failed", curETag, true)
				return
			}
		} else if exists && inm == curETag {
			writeConflict(w, "precondition_failed", "If-None-Match condition failed", curETag, true)
			return
		}
	}
	mode := os.FileMode(0o644)
	if exists {
		mode = info.Mode().Perm()
	}
	if xm := r.Header.Get("X-Mode"); xm != "" {
		v, err := strconv.ParseUint(strings.TrimPrefix(xm, "0o"), 8, 32)
		if err != nil {
			writeErr(w, 400, "bad_request", "invalid X-Mode: "+xm)
			return
		}
		mode = os.FileMode(v).Perm()
	}
	if err := writeFileAtomic(full, body, mode); err != nil {
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	ws.generation++
	newETag := etagHex(body)
	w.Header().Set("ETag", newETag)
	writeJSON(w, 200, map[string]any{"path": p, "bytes": len(body), "etag": newETag, "generation": ws.generation})
}

func (s *server) entryFor(rel string, info fs.FileInfo) map[string]any {
	typ := "file"
	size := info.Size()
	if info.IsDir() {
		typ = "dir"
		size = 0
	}
	name := path.Base(rel)
	return map[string]any{
		"path":  rel,
		"name":  name,
		"type":  typ,
		"size":  size,
		"mode":  fmt.Sprintf("%04o", info.Mode().Perm()),
		"mtime": info.ModTime().Unix(),
	}
}

func (s *server) listDir(w http.ResponseWriter, r *http.Request, ws *workspace, recursive bool) {
	p, ok := normPath(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "invalid_path", "invalid path")
		return
	}
	base := s.wsDir(ws.id)
	if p != "" {
		full := s.relToOS(ws.id, p)
		info, err := os.Stat(full)
		if err != nil {
			if os.IsNotExist(err) {
				writeErr(w, 404, "not_found", "path not found: "+p)
			} else {
				writeErr(w, 500, "internal_error", err.Error())
			}
			return
		}
		if !info.IsDir() {
			writeErr(w, 400, "not_a_dir", "path is not a directory: "+p)
			return
		}
	}
	entries := make([]map[string]any, 0)
	if recursive {
		start := base
		if p != "" {
			start = s.relToOS(ws.id, p)
		}
		err := filepath.WalkDir(start, func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if full == start {
				return nil
			}
			relOS, err := filepath.Rel(base, full)
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(relOS)
			info, err := d.Info()
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			entries = append(entries, s.entryFor(rel, info))
			return nil
		})
		if err != nil {
			writeErr(w, 500, "internal_error", err.Error())
			return
		}
	} else {
		dir := base
		if p != "" {
			dir = s.relToOS(ws.id, p)
		}
		des, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				writeErr(w, 404, "not_found", "path not found: "+p)
			} else {
				writeErr(w, 500, "internal_error", err.Error())
			}
			return
		}
		for _, d := range des {
			info, err := d.Info()
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				writeErr(w, 500, "internal_error", err.Error())
				return
			}
			rel := d.Name()
			if p != "" {
				rel = p + "/" + d.Name()
			}
			entries = append(entries, s.entryFor(rel, info))
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i]["path"].(string) < entries[j]["path"].(string)
	})
	writeJSON(w, 200, map[string]any{"entries": entries})
}

func (s *server) deleteNode(w http.ResponseWriter, r *http.Request, ws *workspace) {
	var req struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad_request", "invalid JSON body")
		return
	}
	p, ok := normPath(req.Path)
	if !ok || p == "" {
		writeErr(w, 400, "invalid_path", "invalid path")
		return
	}
	if isReadonly(ws, p) {
		writeErr(w, 403, "readonly_prefix", "path is under a read-only prefix: "+p)
		return
	}
	full := s.relToOS(ws.id, p)
	info, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, 404, "not_found", "path not found: "+p)
		} else {
			writeErr(w, 500, "internal_error", err.Error())
		}
		return
	}
	if info.IsDir() {
		children, err := os.ReadDir(full)
		if err != nil {
			writeErr(w, 500, "internal_error", err.Error())
			return
		}
		if len(children) > 0 && !req.Recursive {
			writeErr(w, 409, "dir_not_empty", "directory not empty: "+p)
			return
		}
		if err := os.RemoveAll(full); err != nil {
			writeErr(w, 500, "internal_error", err.Error())
			return
		}
	} else if err := os.Remove(full); err != nil {
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	ws.generation++
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func (s *server) moveNode(w http.ResponseWriter, r *http.Request, ws *workspace) {
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Overwrite bool   `json:"overwrite"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad_request", "invalid JSON body")
		return
	}
	from, ok1 := normPath(req.From)
	to, ok2 := normPath(req.To)
	if !ok1 || !ok2 || from == "" || to == "" {
		writeErr(w, 400, "invalid_path", "invalid from/to path")
		return
	}
	if isReadonly(ws, from) || isReadonly(ws, to) {
		writeErr(w, 403, "readonly_prefix", "path is under a read-only prefix")
		return
	}
	fromFull := s.relToOS(ws.id, from)
	toFull := s.relToOS(ws.id, to)
	src, err := os.Lstat(fromFull)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, 404, "not_found", "source not found: "+from)
		} else {
			writeErr(w, 500, "internal_error", err.Error())
		}
		return
	}
	if from == to {
		writeJSON(w, 200, map[string]any{"moved": true})
		return
	}
	if src.IsDir() && strings.HasPrefix(to, from+"/") {
		writeErr(w, 400, "invalid_path", "cannot move a directory into itself")
		return
	}
	if _, err := os.Lstat(toFull); err == nil {
		if !req.Overwrite {
			writeErr(w, 409, "already_exists", "destination already exists: "+to)
			return
		}
		if err := os.RemoveAll(toFull); err != nil {
			writeErr(w, 500, "internal_error", err.Error())
			return
		}
	}
	if err := os.MkdirAll(filepath.Dir(toFull), 0o755); err != nil {
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	if err := os.Rename(fromFull, toFull); err != nil {
		writeErr(w, 500, "internal_error", err.Error())
		return
	}
	ws.generation++
	writeJSON(w, 200, map[string]any{"moved": true})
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

func (s *server) state(w http.ResponseWriter, r *http.Request, ws *workspace) {
	stateFull := s.relToOS(ws.id, stateRel)
	curData, readErr := os.ReadFile(stateFull)
	exists := readErr == nil
	if info, err := os.Stat(stateFull); err == nil && info.IsDir() {
		exists = false
	}
	curETag := ""
	if exists {
		curETag = etagHex(curData)
	}
	checkCond := func() bool {
		if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
			if !exists || (ifMatch != "*" && ifMatch != curETag) {
				writeConflict(w, "state_conflict", "agent state changed since it was read", curETag, exists)
				return false
			}
		}
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			if inm == "*" {
				if exists {
					writeConflict(w, "state_conflict", "agent state already exists", curETag, true)
					return false
				}
			} else if exists && inm == curETag {
				writeConflict(w, "state_conflict", "agent state changed since it was read", curETag, true)
				return false
			}
		}
		return true
	}
	storeState := func(obj map[string]any) {
		data, _ := json.Marshal(obj)
		if err := writeFileAtomic(stateFull, data, 0o644); err != nil {
			writeErr(w, 500, "internal_error", err.Error())
			return
		}
		ws.generation++
		w.Header().Set("ETag", etagHex(data))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(data)
	}
	switch r.Method {
	case http.MethodGet:
		if !exists {
			// Match workspace.Store.GetState: missing state is not an error,
			// has no ETag, and is an empty JSON object.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("{}"))
			return
		}
		w.Header().Set("ETag", curETag)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(curData)
	case http.MethodPut:
		data, err := io.ReadAll(io.LimitReader(r.Body, maxStateBody))
		if err != nil {
			writeErr(w, 400, "bad_request", err.Error())
			return
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
			writeErr(w, 400, "bad_request", "state must be a JSON object")
			return
		}
		if !checkCond() {
			return
		}
		storeState(obj)
	case http.MethodPatch:
		data, err := io.ReadAll(io.LimitReader(r.Body, maxStateBody))
		if err != nil {
			writeErr(w, 400, "bad_request", err.Error())
			return
		}
		var patch map[string]any
		if err := json.Unmarshal(data, &patch); err != nil || patch == nil {
			writeErr(w, 400, "bad_request", "patch must be a JSON object")
			return
		}
		cur := map[string]any{}
		if exists {
			if err := json.Unmarshal(curData, &cur); err != nil || cur == nil {
				writeErr(w, 500, "state_corrupt", "agent state is not a JSON object")
				return
			}
		}
		if !checkCond() {
			return
		}
		storeState(mergePatch(cur, patch))
	default:
		writeErr(w, 405, "method_not_allowed", "method not allowed")
	}
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8790", "listen address")
	root := flag.String("root", "/run/agentfs", "directory holding one subdirectory per workspace")
	flag.Parse()
	if err := os.MkdirAll(*root, 0o755); err != nil {
		log.Fatalf("fsstub: create root %s: %v", *root, err)
	}
	s := &server{root: *root, ws: map[string]*workspace{}}
	if err := s.scan(); err != nil {
		log.Fatalf("fsstub: scan root %s: %v", *root, err)
	}
	log.Printf("fsstub listening on http://%s (root %s, %d existing workspaces)", *listen, *root, len(s.ws))
	if err := http.ListenAndServe(*listen, http.HandlerFunc(s.serveHTTP)); err != nil {
		log.Fatalf("fsstub: %v", err)
	}
}
