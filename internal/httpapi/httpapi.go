package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/app"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/workspace"
)

type Server struct {
	app *app.App
}

func NewHandler(a *app.App) http.Handler {
	s := &Server{app: a}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", wrap(s.health))
	mux.HandleFunc("GET /pool", wrap(s.getPool))
	mux.HandleFunc("POST /pool/warm", wrap(s.warmPool))
	mux.HandleFunc("POST /workspaces", wrap(s.createWorkspace))
	mux.HandleFunc("GET /workspaces", wrap(s.listWorkspaces))
	mux.HandleFunc("GET /workspaces/{id}", wrap(s.getWorkspace))
	mux.HandleFunc("DELETE /workspaces/{id}", wrap(s.deleteWorkspace))
	mux.HandleFunc("GET /workspaces/{id}/files", wrap(s.readFile))
	mux.HandleFunc("PUT /workspaces/{id}/files", wrap(s.writeFile))
	mux.HandleFunc("DELETE /workspaces/{id}/files", wrap(s.deleteFile))
	mux.HandleFunc("GET /workspaces/{id}/list", wrap(s.listFiles))
	mux.HandleFunc("GET /workspaces/{id}/tree", wrap(s.treeFiles))
	mux.HandleFunc("POST /workspaces/{id}/move", wrap(s.moveFile))
	mux.HandleFunc("GET /workspaces/{id}/state", wrap(s.getState))
	mux.HandleFunc("PUT /workspaces/{id}/state", wrap(s.putState))
	mux.HandleFunc("PATCH /workspaces/{id}/state", wrap(s.patchState))
	mux.HandleFunc("POST /workspaces/{id}/clone", wrap(s.cloneWorkspace))
	mux.HandleFunc("POST /exec", wrap(s.execOnce))
	mux.HandleFunc("POST /computes", wrap(s.attachCompute))
	mux.HandleFunc("GET /computes", wrap(s.listComputes))
	mux.HandleFunc("GET /computes/{id}", wrap(s.getCompute))
	mux.HandleFunc("POST /computes/{id}/exec", wrap(s.execOnCompute))
	mux.HandleFunc("POST /computes/{id}/detach", wrap(s.detachCompute))
	mux.HandleFunc("POST /computes/{id}/destroy", wrap(s.destroyCompute))
	mux.HandleFunc("POST /computes/{id}/pause", wrap(s.notImplemented))
	mux.HandleFunc("POST /computes/{id}/resume", wrap(s.notImplemented))
	mux.HandleFunc("GET /metrics", wrap(s.getMetrics))
	return mux
}

type apiFunc func(http.ResponseWriter, *http.Request) error

func wrap(fn apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeErr(w, err)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, obj any) error {
	body, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, err = w.Write(body)
	return err
}

func writeErr(w http.ResponseWriter, err error) {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		body := map[string]any{"error": ae.Message, "code": ae.Code}
		for k, v := range ae.Details {
			if k == "error" || k == "code" {
				continue
			}
			body[k] = v
		}
		_ = writeJSON(w, ae.Status, body)
		return
	}
	_ = writeJSON(w, 500, map[string]any{"error": fmt.Sprintf("%T: %v", err, err), "code": "internal_error"})
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil && err != io.EOF {
		return apierr.New(400, "bad_request", err.Error())
	}
	return nil
}

func secondsToDuration(sec *float64) *time.Duration {
	if sec == nil {
		return nil
	}
	d := time.Duration(*sec * float64(time.Second))
	return &d
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, 200, map[string]any{
		"ok":       true,
		"data_dir": s.app.DataDir,
		"runtime":  s.app.RuntimeName,
		"pool":     s.app.Manager.PoolStatus(),
	})
}

func (s *Server) getPool(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, 200, map[string]any{"pool": s.app.Manager.PoolStatus()})
}

func (s *Server) warmPool(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Timeout *float64 `json:"timeout"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	timeout := 60.0
	if req.Timeout != nil {
		timeout = *req.Timeout
	}
	ok := s.app.Manager.WarmUp(time.Duration(timeout * float64(time.Second)))
	return writeJSON(w, 200, map[string]any{"ok": ok, "pool": s.app.Manager.PoolStatus()})
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	ws, err := s.app.Store.Create(req.ID)
	if err != nil {
		return err
	}
	return writeJSON(w, 201, ws)
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, 200, map[string]any{
		"workspaces": s.app.Store.List(),
		"computes":   s.app.Manager.ListComputes(),
	})
}

func (s *Server) getWorkspace(w http.ResponseWriter, r *http.Request) error {
	ws, err := s.app.Store.Get(r.PathValue("id"))
	if err != nil {
		return err
	}
	return writeJSON(w, 200, ws)
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if _, err := s.app.Store.Get(id); err != nil {
		return err
	}
	if s.app.Manager != nil {
		if s.app.Manager.HasAttachedWorkspace(id) {
			return apierr.Newf(409, "workspace_in_use", "workspace %s still has attached computes; detach them first", id)
		}
		s.app.Manager.EvictHotWorkspace(id)
	}
	if err := s.app.Store.Delete(id); err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"deleted": id})
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rel := r.URL.Query().Get("path")
	data, etag, err := s.app.Store.ReadFile(id, rel)
	if err != nil {
		return err
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(200)
	_, err = w.Write(data)
	return err
}

const maxWriteBody = 64 << 20

func (s *Server) writeFile(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rel := r.URL.Query().Get("path")
	if rel == "" {
		return apierr.New(400, "bad_request", "query parameter 'path' is required")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWriteBody)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return apierr.Newf(413, "too_large", "request body exceeds %d bytes", mbe.Limit)
		}
		return err
	}
	n, etag, err := s.app.Store.WriteFile(id, rel, data, stateWriteOptions(r))
	if err != nil {
		return err
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	return writeJSON(w, 200, map[string]any{"workspace": id, "path": rel, "bytes": n, "etag": etag})
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rel := r.URL.Query().Get("path")
	entries, err := s.app.Store.ListFiles(id, rel)
	if err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"workspace": id, "entries": entries})
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rel := r.URL.Query().Get("path")
	if rel == "" {
		return apierr.New(400, "bad_request", "query parameter 'path' is required")
	}
	recursive := r.URL.Query().Get("recursive") == "1" || r.URL.Query().Get("recursive") == "true"
	if err := s.app.Store.DeleteFile(id, rel, recursive); err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"workspace": id, "path": rel, "deleted": true})
}

func (s *Server) treeFiles(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rel := r.URL.Query().Get("path")
	entries, err := s.app.Store.Tree(id, rel)
	if err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"workspace": id, "entries": entries})
}

func (s *Server) moveFile(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Overwrite bool   `json:"overwrite"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.From == "" || req.To == "" {
		return apierr.New(400, "bad_request", "'from' and 'to' are required")
	}
	if err := s.app.Store.Move(id, req.From, req.To, req.Overwrite); err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"workspace": id, "from": req.From, "to": req.To, "moved": true})
}

func stateWriteOptions(r *http.Request) workspace.StateWriteOptions {
	return workspace.StateWriteOptions{
		IfMatch:     r.Header.Get("If-Match"),
		IfNoneMatch: r.Header.Get("If-None-Match"),
	}
}

func stateHeaderMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(p, "W/")
		p = strings.TrimPrefix(p, "w/")
		p = strings.Trim(p, `"`)
		if p == etag {
			return true
		}
	}
	return false
}

func decodeStateObject(r *http.Request) (map[string]any, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, apierr.New(400, "bad_request", "request body must be a JSON object")
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil || state == nil {
		return nil, apierr.Newf(400, "bad_request", "state must be a JSON object: %v", err)
	}
	return state, nil
}

func (s *Server) getState(w http.ResponseWriter, r *http.Request) error {
	st, err := s.app.Store.GetState(r.PathValue("id"))
	if err != nil {
		return err
	}
	if st.Exists && stateHeaderMatches(r.Header.Get("If-None-Match"), st.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	return writeJSON(w, 200, st)
}

func (s *Server) putState(w http.ResponseWriter, r *http.Request) error {
	state, err := decodeStateObject(r)
	if err != nil {
		return err
	}
	st, err := s.app.Store.PutState(r.PathValue("id"), state, stateWriteOptions(r))
	if err != nil {
		return err
	}
	return writeJSON(w, 200, st)
}

func (s *Server) patchState(w http.ResponseWriter, r *http.Request) error {
	patch, err := decodeStateObject(r)
	if err != nil {
		return err
	}
	st, err := s.app.Store.PatchState(r.PathValue("id"), patch, stateWriteOptions(r))
	if err != nil {
		return err
	}
	return writeJSON(w, 200, st)
}

func (s *Server) cloneWorkspace(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	ws, err := s.app.Store.Clone(r.PathValue("id"), req.ID)
	if err != nil {
		return err
	}
	return writeJSON(w, 201, ws)
}

type execBody struct {
	Workspace      string            `json:"workspace"`
	Branch         string            `json:"branch"`
	Cmd            *string           `json:"cmd"`
	Command        *string           `json:"command"`
	Argv           []string          `json:"argv"`
	Spec           string            `json:"spec"`
	Keep           bool              `json:"keep"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Timeout        *float64          `json:"timeout"`
	MaxOutputBytes *int              `json:"max_output_bytes"`
}

func pickCommand(cmd, command *string) string {
	if cmd != nil {
		return *cmd
	}
	if command != nil {
		return *command
	}
	return ""
}

func (s *Server) execOnce(w http.ResponseWriter, r *http.Request) error {
	t0 := time.Now()
	var req execBody
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Workspace == "" {
		return apierr.New(400, "bad_request", "'workspace' is required")
	}
	if req.Cmd == nil && req.Command == nil && len(req.Argv) == 0 {
		return apierr.New(400, "bad_request", "'cmd' or 'argv' is required")
	}
	resp, err := s.app.Manager.ExecRequest(
		r.Context(), req.Workspace, req.Branch, pickCommand(req.Cmd, req.Command), req.Argv,
		req.Spec, req.Keep, req.Cwd, req.Env, secondsToDuration(req.Timeout), req.MaxOutputBytes, t0,
	)
	if err != nil {
		return err
	}
	return writeJSON(w, 200, resp)
}

func (s *Server) attachCompute(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Workspace string `json:"workspace"`
		Spec      string `json:"spec"`
		Branch    string `json:"branch"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Workspace == "" {
		return apierr.New(400, "bad_request", "'workspace' is required")
	}
	c, meta, err := s.app.Manager.Attach(r.Context(), req.Workspace, req.Spec, req.Branch)
	if err != nil {
		return err
	}
	return writeJSON(w, 201, map[string]any{
		"compute":          c.Info(),
		"attach_ms":        meta.AttachMs,
		"warm_hit":         meta.WarmHit,
		"attach_breakdown": meta.Breakdown,
	})
}

func (s *Server) listComputes(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, 200, map[string]any{"computes": s.app.Manager.ListComputes()})
}

func (s *Server) getCompute(w http.ResponseWriter, r *http.Request) error {
	info, err := s.app.Manager.GetCompute(r.PathValue("id"))
	if err != nil {
		return err
	}
	return writeJSON(w, 200, info)
}

type execOnBody struct {
	Cmd            *string           `json:"cmd"`
	Command        *string           `json:"command"`
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Timeout        *float64          `json:"timeout"`
	MaxOutputBytes *int              `json:"max_output_bytes"`
}

func (s *Server) execOnCompute(w http.ResponseWriter, r *http.Request) error {
	t0 := time.Now()
	computeID := r.PathValue("id")
	var req execOnBody
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Cmd == nil && req.Command == nil && len(req.Argv) == 0 {
		return apierr.New(400, "bad_request", "'cmd' or 'argv' is required")
	}
	cmd := pickCommand(req.Cmd, req.Command)
	res, timings, err := s.app.Manager.ExecOn(r.Context(), computeID, cmd, req.Argv, req.Cwd, req.Env, secondsToDuration(req.Timeout), req.MaxOutputBytes)
	if err != nil {
		return err
	}
	info, err := s.app.Manager.GetCompute(computeID)
	if err != nil {
		return err
	}
	var cmdAny any = cmd
	if len(req.Argv) > 0 {
		cmdAny = req.Argv
	}
	attachPtr := info.AttachMs
	execPtr := timings.ExecMs
	wallPtr := timings.WallMs
	s.app.Metrics.Add(metrics.Record{
		Workspace:       info.WorkspaceID,
		Spec:            info.Spec,
		Command:         cmdAny,
		ComputeID:       computeID,
		WarmHit:         info.WarmHit,
		AttachBreakdown: info.AttachBreakdown,
		AttachMs:        &attachPtr,
		FirstOutputMs:   timings.FirstOutputMs,
		ExecMs:          &execPtr,
		HandoffMs:       nil,
		ExitCode:        res.ExitCode,
		TimedOut:        res.TimedOut,
		Truncated:       res.Truncated,
		Kept:            true,
		WallMs:          &wallPtr,
	})
	resp := struct {
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		ExitCode  int    `json:"exit_code"`
		TimedOut  bool   `json:"timed_out"`
		Truncated bool   `json:"truncated"`
		ComputeID string `json:"compute_id"`
		Attached  bool   `json:"attached"`
		Latency   struct {
			AttachMs      float64  `json:"attach_ms"`
			FirstOutputMs *float64 `json:"first_output_ms"`
			ExecMs        float64  `json:"exec_ms"`
			WallMs        float64  `json:"wall_ms"`
		} `json:"latency"`
	}{
		Stdout:    res.Stdout,
		Stderr:    res.Stderr,
		ExitCode:  res.ExitCode,
		TimedOut:  res.TimedOut,
		Truncated: res.Truncated,
		ComputeID: computeID,
		Attached:  true,
	}
	resp.Latency.AttachMs = info.AttachMs
	resp.Latency.FirstOutputMs = timings.FirstOutputMs
	resp.Latency.ExecMs = timings.ExecMs
	resp.Latency.WallMs = timings.WallMs
	_ = t0
	return writeJSON(w, 200, resp)
}

func (s *Server) detachCompute(w http.ResponseWriter, r *http.Request) error {
	info, err := s.app.Manager.Detach(r.PathValue("id"), nil)
	if err != nil {
		return err
	}
	return writeJSON(w, 200, info)
}

func (s *Server) destroyCompute(w http.ResponseWriter, r *http.Request) error {
	info, err := s.app.Manager.Destroy(r.PathValue("id"))
	if err != nil {
		return err
	}
	return writeJSON(w, 200, info)
}

func (s *Server) notImplemented(w http.ResponseWriter, r *http.Request) error {
	action := "pause"
	if strings.HasSuffix(r.URL.Path, "/resume") {
		action = "resume"
	}
	return apierr.Newf(501, "not_implemented", "'%s' needs memory snapshots and is planned for v2", action)
}

func (s *Server) getMetrics(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, 200, map[string]any{
		"summary": s.app.Metrics.Summary(),
		"records": s.app.Metrics.Records(),
	})
}
