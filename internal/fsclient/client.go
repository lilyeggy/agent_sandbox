// Package fsclient is an HTTP client for the external workspace filesystem
// service (FS HTTP API v0). It maps every non-2xx response to *apierr.Error so
// the sandbox HTTP layer can pass the FS status/code through unchanged.
package fsclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"agent-sandbox/internal/apierr"
)

// DefaultTimeout bounds every single FS request so a slow FS cannot hang the
// sandbox control plane.
const DefaultTimeout = 15 * time.Second

type Client struct {
	BaseURL string
	HTTP    *http.Client
	Timeout time.Duration
}

// New returns a client for baseURL (trailing slashes are stripped). Every
// request carries a context deadline of Timeout (default 15s).
func New(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{},
		Timeout: DefaultTimeout,
	}
}

type WorkspaceInfo struct {
	ID         string  `json:"id"`
	Generation int64   `json:"generation"`
	CreatedAt  float64 `json:"created_at"`
}

type Entry struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	Mode  string `json:"mode"`
	Mtime int64  `json:"mtime"`
}

type FileMeta struct {
	ETag  string
	Mode  string
	Mtime int64
}

type PutOptions struct {
	IfMatch     string
	IfNoneMatch string
	Mode        string
}

type PutResult struct {
	Path       string `json:"path"`
	Bytes      int    `json:"bytes"`
	ETag       string `json:"etag"`
	Generation int64  `json:"generation"`
}

func fsUnavailable(err error) error {
	return apierr.Newf(503, "fs_unavailable", "filesystem service unavailable: %v", err)
}

func parseError(resp *http.Response, data []byte) error {
	var e struct {
		Error       string `json:"error"`
		Code        string `json:"code"`
		CurrentETag string `json:"current_etag"`
	}
	_ = json.Unmarshal(data, &e)
	code := e.Code
	if code == "" {
		code = "fs_error"
	}
	msg := e.Error
	if msg == "" {
		msg = strings.TrimSpace(string(data))
	}
	if msg == "" {
		msg = fmt.Sprintf("filesystem service returned status %d", resp.StatusCode)
	}
	ae := &apierr.Error{Status: resp.StatusCode, Code: code, Message: msg}
	etag := e.CurrentETag
	if etag == "" && resp.StatusCode == http.StatusConflict {
		// File CAS failures may only carry the current ETag in the header.
		etag = resp.Header.Get("ETag")
	}
	if etag != "" {
		ae.Details = map[string]any{"current_etag": etag}
	}
	return ae
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, headers map[string]string, out any) (*http.Response, []byte, error) {
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(rctx, method, u, rd)
	if err != nil {
		return nil, nil, fsUnavailable(err)
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, fsUnavailable(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp, nil, fsUnavailable(err)
	}
	if resp.StatusCode >= 400 {
		return resp, data, parseError(resp, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp, data, apierr.Newf(503, "fs_unavailable", "filesystem service returned invalid JSON: %v", err)
		}
	}
	return resp, data, nil
}

func wsBase(id string) string {
	return "/v1/workspaces/" + url.PathEscape(id)
}

func jsonHeaders(extra map[string]string) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range extra {
		if v != "" {
			h[k] = v
		}
	}
	return h
}

func (c *Client) Health(ctx context.Context) error {
	_, _, err := c.do(ctx, http.MethodGet, "/healthz", nil, nil, nil, nil)
	return err
}

func (c *Client) CreateWorkspace(ctx context.Context, id string, readonlyPrefixes []string) (WorkspaceInfo, error) {
	body := map[string]any{"id": id}
	if len(readonlyPrefixes) > 0 {
		body["readonly_prefixes"] = readonlyPrefixes
	}
	payload, _ := json.Marshal(body)
	var out WorkspaceInfo
	_, _, err := c.do(ctx, http.MethodPost, "/v1/workspaces", nil, payload, jsonHeaders(nil), &out)
	return out, err
}

func (c *Client) ListWorkspaces(ctx context.Context) ([]WorkspaceInfo, error) {
	var out struct {
		Workspaces []WorkspaceInfo `json:"workspaces"`
	}
	_, _, err := c.do(ctx, http.MethodGet, "/v1/workspaces", nil, nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Workspaces, nil
}

func (c *Client) GetWorkspace(ctx context.Context, id string) (WorkspaceInfo, error) {
	var out WorkspaceInfo
	_, _, err := c.do(ctx, http.MethodGet, wsBase(id), nil, nil, nil, &out)
	return out, err
}

type BranchInfo struct {
	Name string `json:"name"`
}

func (c *Client) ListBranches(ctx context.Context, id string) ([]BranchInfo, error) {
	var out struct {
		Branches []BranchInfo `json:"branches"`
	}
	_, _, err := c.do(ctx, http.MethodGet, wsBase(id)+"/branches", nil, nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Branches, nil
}

func (c *Client) DeleteWorkspace(ctx context.Context, id string) error {
	_, _, err := c.do(ctx, http.MethodDelete, wsBase(id), nil, nil, nil, nil)
	return err
}

func (c *Client) CloneWorkspace(ctx context.Context, id, newID string) (WorkspaceInfo, error) {
	payload, _ := json.Marshal(map[string]any{"id": newID})
	var out WorkspaceInfo
	_, _, err := c.do(ctx, http.MethodPost, wsBase(id)+"/clone", nil, payload, jsonHeaders(nil), &out)
	return out, err
}

func (c *Client) Read(ctx context.Context, id, rel string) ([]byte, FileMeta, error) {
	resp, data, err := c.do(ctx, http.MethodGet, wsBase(id)+"/read", url.Values{"path": {rel}}, nil, nil, nil)
	if err != nil {
		return nil, FileMeta{}, err
	}
	meta := FileMeta{
		ETag: resp.Header.Get("ETag"),
		Mode: resp.Header.Get("X-Mode"),
	}
	if v := resp.Header.Get("X-Mtime"); v != "" {
		meta.Mtime, _ = strconv.ParseInt(v, 10, 64)
	}
	return data, meta, nil
}

func (c *Client) PutFile(ctx context.Context, id, rel string, data []byte, opts PutOptions) (PutResult, error) {
	headers := map[string]string{
		"Content-Type":  "application/octet-stream",
		"If-Match":      opts.IfMatch,
		"If-None-Match": opts.IfNoneMatch,
		"X-Mode":        opts.Mode,
	}
	if data == nil {
		data = []byte{}
	}
	var out PutResult
	resp, _, err := c.do(ctx, http.MethodPut, wsBase(id)+"/file", url.Values{"path": {rel}}, data, headers, &out)
	if err != nil {
		return PutResult{}, err
	}
	if out.ETag == "" {
		out.ETag = resp.Header.Get("ETag")
	}
	return out, nil
}

func (c *Client) List(ctx context.Context, id, rel string) ([]Entry, error) {
	var out struct {
		Entries []Entry `json:"entries"`
	}
	_, _, err := c.do(ctx, http.MethodGet, wsBase(id)+"/list", url.Values{"path": {rel}}, nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Entries, nil
}

func (c *Client) Tree(ctx context.Context, id, rel string) ([]Entry, error) {
	var out struct {
		Entries []Entry `json:"entries"`
	}
	_, _, err := c.do(ctx, http.MethodGet, wsBase(id)+"/tree", url.Values{"path": {rel}}, nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Entries, nil
}

func (c *Client) Delete(ctx context.Context, id, rel string, recursive bool) error {
	payload, _ := json.Marshal(map[string]any{"path": rel, "recursive": recursive})
	_, _, err := c.do(ctx, http.MethodPost, wsBase(id)+"/delete", nil, payload, jsonHeaders(nil), nil)
	return err
}

func (c *Client) Move(ctx context.Context, id, from, to string, overwrite bool) error {
	payload, _ := json.Marshal(map[string]any{"from": from, "to": to, "overwrite": overwrite})
	_, _, err := c.do(ctx, http.MethodPost, wsBase(id)+"/move", nil, payload, jsonHeaders(nil), nil)
	return err
}

// GetState returns the raw state JSON and its ETag. A missing state document
// is reported as ("{}", "", nil), matching workspace.Store.GetState's
// Exists=false semantics. A missing workspace (code workspace_not_found) is
// still an error.
func (c *Client) GetState(ctx context.Context, id string) ([]byte, string, error) {
	resp, data, err := c.do(ctx, http.MethodGet, wsBase(id)+"/state", nil, nil, nil, nil)
	if err != nil {
		var ae *apierr.Error
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound && ae.Code == "not_found" {
			return []byte("{}"), "", nil
		}
		return nil, "", err
	}
	return data, resp.Header.Get("ETag"), nil
}

func (c *Client) PutState(ctx context.Context, id string, stateJSON []byte, ifMatch, ifNoneMatch string) ([]byte, string, error) {
	headers := jsonHeaders(map[string]string{"If-Match": ifMatch, "If-None-Match": ifNoneMatch})
	resp, data, err := c.do(ctx, http.MethodPut, wsBase(id)+"/state", nil, stateJSON, headers, nil)
	if err != nil {
		return nil, "", err
	}
	return data, resp.Header.Get("ETag"), nil
}

func (c *Client) PatchState(ctx context.Context, id string, patchJSON []byte, ifMatch, ifNoneMatch string) ([]byte, string, error) {
	headers := jsonHeaders(map[string]string{"If-Match": ifMatch, "If-None-Match": ifNoneMatch})
	resp, data, err := c.do(ctx, http.MethodPatch, wsBase(id)+"/state", nil, patchJSON, headers, nil)
	if err != nil {
		return nil, "", err
	}
	return data, resp.Header.Get("ETag"), nil
}
