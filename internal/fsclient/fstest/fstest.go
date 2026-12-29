// Package fstest provides an in-memory fake of the external FS HTTP API v0
// (contract endpoints 0-12) for tests. It is a test helper only and must not
// be imported by production code.
package fstest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxFileBody = 64 << 20

var idRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

type node struct {
	isDir bool
	data  []byte
	mode  os.FileMode
	mtime int64
}

type workspace struct {
	id         string
	generation int64
	createdAt  float64
	readonly   []string
	nodes      map[string]*node
}

type FS struct {
	mu sync.Mutex
	ws map[string]*workspace
}

func New() *FS {
	return &FS{ws: map[string]*workspace{}}
}

// Handler returns the http.Handler implementing the fake FS.
func (f *FS) Handler() http.Handler { return http.HandlerFunc(f.serveHTTP) }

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
	writeJSON(w, statusConflict, body)
}

const statusConflict = 409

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

func parentOf(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	return p[:i]
}

func (f *FS) wsInfo(ws *workspace) map[string]any {
	return map[string]any{"id": ws.id, "generation": ws.generation, "created_at": ws.createdAt}
}

func (f *FS) lookup(id string) (*workspace, bool) {
	if !idRe.MatchString(id) {
		return nil, false
	}
	ws, ok := f.ws[id]
	return ws, ok
}

func (f *FS) ensureParents(ws *workspace, p string) bool {
	parts := strings.Split(p, "/")
	cur := ""
	for i := 0; i < len(parts)-1; i++ {
		if cur == "" {
			cur = parts[i]
		} else {
			cur = cur + "/" + parts[i]
		}
		if n, ok := ws.nodes[cur]; ok {
			if !n.isDir {
				return false
			}
			continue
		}
		ws.nodes[cur] = &node{isDir: true, mode: 0o755, mtime: time.Now().Unix()}
	}
	return true
}

func (f *FS) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	// v1 / workspaces / {id} [ / action ]
	if len(parts) < 2 || parts[0] != "v1" || parts[1] != "workspaces" {
		writeErr(w, 404, "not_found", "unknown endpoint")
		return
	}
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodPost:
			f.createWorkspace(w, r)
		case http.MethodGet:
			f.listWorkspaces(w, r)
		default:
			writeErr(w, 405, "method_not_allowed", "method not allowed")
		}
		return
	}
	id := parts[2]
	if len(parts) == 3 {
		switch r.Method {
		case http.MethodGet:
			f.getWorkspace(w, id)
		case http.MethodDelete:
			f.deleteWorkspace(w, id)
		default:
			writeErr(w, 405, "method_not_allowed", "method not allowed")
		}
		return
	}
	action := parts[3]
	f.mu.Lock()
	defer f.mu.Unlock()
	ws, ok := f.lookup(id)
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
		f.cloneWorkspace(w, r, ws)
	case "read":
		f.readFile(w, r, ws)
	case "file":
		f.putFile(w, r, ws)
	case "list":
		f.listDir(w, r, ws, false)
	case "tree":
		f.listDir(w, r, ws, true)
	case "delete":
		f.deleteNode(w, r, ws)
	case "move":
		f.moveNode(w, r, ws)
	case "state":
		f.state(w, r, ws)
	default:
		writeErr(w, 404, "not_found", "unknown endpoint")
	}
}

func (f *FS) createWorkspace(w http.ResponseWriter, r *http.Request) {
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
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.ws[req.ID]; ok {
		writeErr(w, 409, "workspace_exists", "workspace already exists: "+req.ID)
		return
	}
	ws := &workspace{
		id:         req.ID,
		generation: 1,
		createdAt:  float64(time.Now().UnixNano()) / 1e9,
		readonly:   normReadonly(req.ReadonlyPrefixes),
		nodes:      map[string]*node{},
	}
	f.ws[req.ID] = ws
	writeJSON(w, 200, f.wsInfo(ws))
}

func (f *FS) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.ws))
	for id := range f.ws {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, f.wsInfo(f.ws[id]))
	}
	writeJSON(w, 200, map[string]any{"workspaces": out})
}

func (f *FS) getWorkspace(w http.ResponseWriter, id string) {
	if !idRe.MatchString(id) {
		writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+id)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ws, ok := f.ws[id]
	if !ok {
		writeErr(w, 404, "workspace_not_found", "workspace not found: "+id)
		return
	}
	writeJSON(w, 200, f.wsInfo(ws))
}

func (f *FS) deleteWorkspace(w http.ResponseWriter, id string) {
	if !idRe.MatchString(id) {
		writeErr(w, 400, "invalid_workspace_id", "invalid workspace id: "+id)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.ws[id]; !ok {
		writeErr(w, 404, "workspace_not_found", "workspace not found: "+id)
		return
	}
	delete(f.ws, id)
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func (f *FS) cloneWorkspace(w http.ResponseWriter, r *http.Request, src *workspace) {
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
	if _, ok := f.ws[req.ID]; ok {
		writeErr(w, 409, "workspace_exists", "workspace already exists: "+req.ID)
		return
	}
	nodes := make(map[string]*node, len(src.nodes))
	for k, n := range src.nodes {
		cp := &node{isDir: n.isDir, mode: n.mode, mtime: n.mtime}
		if n.data != nil {
			cp.data = append([]byte(nil), n.data...)
		}
		nodes[k] = cp
	}
	readonly := append([]string(nil), src.readonly...)
	ws := &workspace{
		id:         req.ID,
		generation: 1,
		createdAt:  float64(time.Now().UnixNano()) / 1e9,
		readonly:   readonly,
		nodes:      nodes,
	}
	f.ws[req.ID] = ws
	writeJSON(w, 200, map[string]any{"id": ws.id, "generation": ws.generation})
}

func (f *FS) readFile(w http.ResponseWriter, r *http.Request, ws *workspace) {
	p, ok := normPath(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "invalid_path", "invalid path")
		return
	}
	if p == "" {
		writeErr(w, 400, "is_dir", "path is a directory")
		return
	}
	n, ok := ws.nodes[p]
	if !ok {
		writeErr(w, 404, "not_found", "file not found: "+p)
		return
	}
	if n.isDir {
		writeErr(w, 400, "is_dir", "path is a directory")
		return
	}
	w.Header().Set("ETag", etagHex(n.data))
	w.Header().Set("X-Mode", fmt.Sprintf("%04o", n.mode.Perm()))
	w.Header().Set("X-Mtime", strconv.FormatInt(n.mtime, 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(200)
	_, _ = w.Write(n.data)
}

func (f *FS) putFile(w http.ResponseWriter, r *http.Request, ws *workspace) {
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
	cur, exists := ws.nodes[p]
	if exists && cur.isDir {
		writeErr(w, 409, "is_dir", "path is a directory: "+p)
		return
	}
	curETag := ""
	if exists {
		curETag = etagHex(cur.data)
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
	if !f.ensureParents(ws, p) {
		writeErr(w, 400, "invalid_path", "a parent path component is a file: "+p)
		return
	}
	mode := os.FileMode(0o644)
	if exists {
		mode = cur.mode
	}
	if xm := r.Header.Get("X-Mode"); xm != "" {
		v, err := strconv.ParseUint(strings.TrimPrefix(xm, "0o"), 8, 32)
		if err != nil {
			writeErr(w, 400, "bad_request", "invalid X-Mode: "+xm)
			return
		}
		mode = os.FileMode(v).Perm()
	}
	n := &node{data: append([]byte(nil), body...), mode: mode, mtime: time.Now().Unix()}
	ws.nodes[p] = n
	ws.generation++
	newETag := etagHex(n.data)
	w.Header().Set("ETag", newETag)
	writeJSON(w, 200, map[string]any{"path": p, "bytes": len(body), "etag": newETag, "generation": ws.generation})
}

func (f *FS) listDir(w http.ResponseWriter, r *http.Request, ws *workspace, recursive bool) {
	p, ok := normPath(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "invalid_path", "invalid path")
		return
	}
	if p != "" {
		n, ok := ws.nodes[p]
		if !ok {
			writeErr(w, 404, "not_found", "path not found: "+p)
			return
		}
		if !n.isDir {
			writeErr(w, 400, "not_a_dir", "path is not a directory: "+p)
			return
		}
	}
	entries := make([]map[string]any, 0)
	keys := make([]string, 0, len(ws.nodes))
	for k := range ws.nodes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == p {
			continue
		}
		if recursive {
			if p != "" && !strings.HasPrefix(k, p+"/") {
				continue
			}
		} else if parentOf(k) != p {
			continue
		}
		n := ws.nodes[k]
		typ := "file"
		size := int64(len(n.data))
		if n.isDir {
			typ = "dir"
			size = 0
		}
		name := k
		if i := strings.LastIndex(k, "/"); i >= 0 {
			name = k[i+1:]
		}
		entries = append(entries, map[string]any{
			"path":  k,
			"name":  name,
			"type":  typ,
			"size":  size,
			"mode":  fmt.Sprintf("%04o", n.mode.Perm()),
			"mtime": n.mtime,
		})
	}
	writeJSON(w, 200, map[string]any{"entries": entries})
}

func (f *FS) deleteNode(w http.ResponseWriter, r *http.Request, ws *workspace) {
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
	n, ok := ws.nodes[p]
	if !ok {
		writeErr(w, 404, "not_found", "path not found: "+p)
		return
	}
	if n.isDir {
		hasChildren := false
		for k := range ws.nodes {
			if strings.HasPrefix(k, p+"/") {
				hasChildren = true
				break
			}
		}
		if hasChildren && !req.Recursive {
			writeErr(w, 409, "dir_not_empty", "directory not empty: "+p)
			return
		}
		for k := range ws.nodes {
			if k == p || strings.HasPrefix(k, p+"/") {
				delete(ws.nodes, k)
			}
		}
	} else {
		delete(ws.nodes, p)
	}
	ws.generation++
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func (f *FS) moveNode(w http.ResponseWriter, r *http.Request, ws *workspace) {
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
	src, ok := ws.nodes[from]
	if !ok {
		writeErr(w, 404, "not_found", "source not found: "+from)
		return
	}
	if from == to {
		writeJSON(w, 200, map[string]any{"moved": true})
		return
	}
	if src.isDir && strings.HasPrefix(to, from+"/") {
		writeErr(w, 400, "invalid_path", "cannot move a directory into itself")
		return
	}
	if dst, exists := ws.nodes[to]; exists {
		if !req.Overwrite {
			writeErr(w, 409, "already_exists", "destination already exists: "+to)
			return
		}
		_ = dst
		for k := range ws.nodes {
			if k == to || strings.HasPrefix(k, to+"/") {
				delete(ws.nodes, k)
			}
		}
	}
	if !f.ensureParents(ws, to) {
		writeErr(w, 400, "invalid_path", "a parent path component is a file: "+to)
		return
	}
	type moved struct {
		key string
		n   *node
	}
	var items []moved
	for k, n := range ws.nodes {
		if k == from || strings.HasPrefix(k, from+"/") {
			nk := to + strings.TrimPrefix(k, from)
			items = append(items, moved{key: nk, n: n})
		}
	}
	for k := range ws.nodes {
		if k == from || strings.HasPrefix(k, from+"/") {
			delete(ws.nodes, k)
		}
	}
	for _, it := range items {
		ws.nodes[it.key] = it.n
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

const statePath = ".agent/state.json"

func (f *FS) state(w http.ResponseWriter, r *http.Request, ws *workspace) {
	curNode, exists := ws.nodes[statePath]
	if exists && curNode.isDir {
		exists = false
	}
	curETag := ""
	if exists {
		curETag = etagHex(curNode.data)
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
		f.ensureParents(ws, statePath)
		ws.nodes[statePath] = &node{data: data, mode: 0o644, mtime: time.Now().Unix()}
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
		_, _ = w.Write(curNode.data)
	case http.MethodPut:
		data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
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
		data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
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
			if err := json.Unmarshal(curNode.data, &cur); err != nil || cur == nil {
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
