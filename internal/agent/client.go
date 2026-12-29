package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agent-sandbox/internal/workspace"
)

// Client is a small typed client for the sandboxd HTTP API, designed for
// agents: workspace files, agent state (with ETag CAS), and sandbox exec.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func New(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 120 * time.Second},
	}
}

type APIError struct {
	Status      int
	Code        string
	Message     string
	CurrentETag string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s (status=%d code=%s)", e.Message, e.Status, e.Code)
	}
	return fmt.Sprintf("%s (status=%d)", e.Message, e.Status)
}

func IsConflict(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == "state_conflict"
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, contentType string, headers map[string]string, out any) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, r)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error       string `json:"error"`
			Code        string `json:"code"`
			CurrentETag string `json:"current_etag"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return resp.StatusCode, data, &APIError{
			Status:      resp.StatusCode,
			Code:        e.Code,
			Message:     e.Error,
			CurrentETag: e.CurrentETag,
		}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, data, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, data, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in any, out any) error {
	var body []byte
	if in != nil {
		var err error
		body, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	_, _, err := c.do(ctx, method, path, body, "application/json", nil, out)
	return err
}

func wsPath(id string, suffix string) string {
	return "/workspaces/" + url.PathEscape(id) + suffix
}

func fileQuery(rel string) string {
	return "?path=" + url.QueryEscape(rel)
}

func (c *Client) CreateWorkspace(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodPost, "/workspaces", map[string]any{"id": id}, nil)
}

func (c *Client) ReadFile(ctx context.Context, ws, rel string) ([]byte, error) {
	_, data, err := c.do(ctx, http.MethodGet, wsPath(ws, "/files")+fileQuery(rel), nil, "", nil, nil)
	return data, err
}

func (c *Client) WriteFile(ctx context.Context, ws, rel string, data []byte) error {
	_, _, err := c.do(ctx, http.MethodPut, wsPath(ws, "/files")+fileQuery(rel), data, "application/octet-stream", nil, nil)
	return err
}

func (c *Client) ListFiles(ctx context.Context, ws, rel string) ([]workspace.FileEntry, error) {
	var out struct {
		Entries []workspace.FileEntry `json:"entries"`
	}
	if err := c.doJSON(ctx, http.MethodGet, wsPath(ws, "/list")+fileQuery(rel), nil, &out); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

func (c *Client) Tree(ctx context.Context, ws, rel string) ([]workspace.TreeEntry, error) {
	var out struct {
		Entries []workspace.TreeEntry `json:"entries"`
	}
	if err := c.doJSON(ctx, http.MethodGet, wsPath(ws, "/tree")+fileQuery(rel), nil, &out); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

func (c *Client) DeleteFile(ctx context.Context, ws, rel string, recursive bool) error {
	q := fileQuery(rel)
	if recursive {
		q += "&recursive=1"
	}
	_, _, err := c.do(ctx, http.MethodDelete, wsPath(ws, "/files")+q, nil, "", nil, nil)
	return err
}

func (c *Client) MoveFile(ctx context.Context, ws, from, to string, overwrite bool) error {
	return c.doJSON(ctx, http.MethodPost, wsPath(ws, "/move"), map[string]any{
		"from": from, "to": to, "overwrite": overwrite,
	}, nil)
}

func (c *Client) GetState(ctx context.Context, ws string) (workspace.AgentState, error) {
	var st workspace.AgentState
	err := c.doJSON(ctx, http.MethodGet, wsPath(ws, "/state"), nil, &st)
	return st, err
}

func (c *Client) GetStateConditional(ctx context.Context, ws, ifNoneMatch string) (workspace.AgentState, bool, error) {
	var st workspace.AgentState
	headers := map[string]string{}
	if ifNoneMatch != "" {
		headers["If-None-Match"] = ifNoneMatch
	}
	status, _, err := c.do(ctx, http.MethodGet, wsPath(ws, "/state"), nil, "", headers, &st)
	if err != nil {
		return st, false, err
	}
	if status == http.StatusNotModified {
		return st, true, nil
	}
	return st, false, nil
}

func (c *Client) PutState(ctx context.Context, ws string, state map[string]any, ifMatch, ifNoneMatch string) (workspace.AgentState, error) {
	body, err := json.Marshal(state)
	if err != nil {
		return workspace.AgentState{}, err
	}
	headers := map[string]string{}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	if ifNoneMatch != "" {
		headers["If-None-Match"] = ifNoneMatch
	}
	var st workspace.AgentState
	_, _, err = c.do(ctx, http.MethodPut, wsPath(ws, "/state"), body, "application/json", headers, &st)
	return st, err
}

func (c *Client) PatchState(ctx context.Context, ws string, patch map[string]any, ifMatch string) (workspace.AgentState, error) {
	body, err := json.Marshal(patch)
	if err != nil {
		return workspace.AgentState{}, err
	}
	headers := map[string]string{}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	var st workspace.AgentState
	_, _, err = c.do(ctx, http.MethodPatch, wsPath(ws, "/state"), body, "application/json", headers, &st)
	return st, err
}

type ExecResult struct {
	Workspace string  `json:"workspace"`
	Spec      string  `json:"spec"`
	Stdout    string  `json:"stdout"`
	Stderr    string  `json:"stderr"`
	ExitCode  int     `json:"exit_code"`
	TimedOut  bool    `json:"timed_out"`
	Truncated bool    `json:"truncated"`
	ComputeID string  `json:"compute_id"`
	Attached  bool    `json:"attached"`
	WarmHit   bool    `json:"warm_hit"`
	Latency   Latency `json:"latency"`
}

type Latency struct {
	AttachMs      float64  `json:"attach_ms"`
	FirstOutputMs *float64 `json:"first_output_ms"`
	ExecMs        float64  `json:"exec_ms"`
	HandoffMs     *float64 `json:"handoff_ms"`
	WallMs        float64  `json:"wall_ms"`
}

type ComputeInfo struct {
	ID          string `json:"id"`
	Spec        string `json:"spec"`
	State       string `json:"state"`
	WorkspaceID string `json:"workspace_id"`
}

func (c *Client) Exec(ctx context.Context, ws, cmd, spec string) (ExecResult, error) {
	var res ExecResult
	err := c.doJSON(ctx, http.MethodPost, "/exec", map[string]any{
		"workspace": ws, "cmd": cmd, "spec": spec,
	}, &res)
	return res, err
}

func (c *Client) Attach(ctx context.Context, ws, spec string) (string, error) {
	var out struct {
		Compute ComputeInfo `json:"compute"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/computes", map[string]any{
		"workspace": ws, "spec": spec,
	}, &out); err != nil {
		return "", err
	}
	return out.Compute.ID, nil
}

func (c *Client) ExecOn(ctx context.Context, computeID, cmd string) (ExecResult, error) {
	var res ExecResult
	err := c.doJSON(ctx, http.MethodPost, "/computes/"+url.PathEscape(computeID)+"/exec", map[string]any{
		"cmd": cmd,
	}, &res)
	return res, err
}

func (c *Client) Detach(ctx context.Context, computeID string) error {
	return c.doJSON(ctx, http.MethodPost, "/computes/"+url.PathEscape(computeID)+"/detach", nil, nil)
}

func (c *Client) ListComputes(ctx context.Context) ([]ComputeInfo, error) {
	var out struct {
		Computes []ComputeInfo `json:"computes"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/computes", nil, &out); err != nil {
		return nil, err
	}
	return out.Computes, nil
}
