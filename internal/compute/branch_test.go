package compute

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/models"
	"agent-sandbox/internal/runtime"
	"agent-sandbox/internal/workspace"
)

type recordingRuntime struct {
	mu      sync.Mutex
	paths   map[string]string
	handles map[string]*recordingHandle
}

type recordingHandle struct {
	id   string
	rt   *recordingRuntime
	path string
}

func (r *recordingRuntime) Name() string { return "recording" }

func (r *recordingRuntime) StartIdle(_ context.Context, computeID string, _ models.Spec) (runtime.Handle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := &recordingHandle{id: computeID, rt: r}
	if r.handles == nil {
		r.handles = map[string]*recordingHandle{}
	}
	r.handles[computeID] = h
	return h, nil
}

func (r *recordingRuntime) AttachWorkspace(_ context.Context, h runtime.Handle, workspaceID, workspacePath string) (map[string]float64, error) {
	bh := h.(*recordingHandle)
	r.mu.Lock()
	defer r.mu.Unlock()
	bh.path = workspacePath
	if r.paths == nil {
		r.paths = map[string]string{}
	}
	r.paths[workspaceID+"|"+workspacePath] = workspacePath
	return map[string]float64{"fake_ms": 0.1}, nil
}

func (r *recordingRuntime) Start(ctx context.Context, computeID string, spec models.Spec, workspaceID, workspacePath string) (runtime.Handle, error) {
	h, err := r.StartIdle(ctx, computeID, spec)
	if err != nil {
		return nil, err
	}
	if _, err := r.AttachWorkspace(ctx, h, workspaceID, workspacePath); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *recordingHandle) ComputeID() string { return h.id }
func (h *recordingHandle) PID() int          { return 1 }
func (h *recordingHandle) LastAttachTimings() map[string]float64 {
	return map[string]float64{}
}
func (h *recordingHandle) Exec(context.Context, string, []string, runtime.ExecOptions) (runtime.ExecResult, error) {
	return runtime.ExecResult{}, nil
}
func (h *recordingHandle) Destroy() error {
	r := h.rt
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.handles, h.id)
	return nil
}

func (r *recordingRuntime) attachedPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.paths))
	for _, p := range r.paths {
		out = append(out, p)
	}
	return out
}

func (r *recordingRuntime) handleCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.handles)
}

func newBranchTestFS(t *testing.T, branches map[string][]string) (*httptest.Server, *[]string) {
	t.Helper()
	var requests []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/workspaces/w1":
			_, _ = w.Write([]byte(`{"id":"w1","generation":1,"created_at":1}`))
		case r.URL.Path == "/v1/workspaces/w1/branches" && r.Method == http.MethodGet:
			names := branches["w1"]
			items := make([]map[string]string, 0, len(names))
			for _, n := range names {
				items = append(items, map[string]string{"name": n})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"branches": items})
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"not found","code":"workspace_not_found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func branchError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apierr.Error, got %T: %#v", err, err)
	}
	if ae.Status != status || ae.Code != code {
		t.Fatalf("error = %d %s (%s), want %d %s", ae.Status, ae.Code, ae.Message, status, code)
	}
}

func TestBranchMountSourceAndValidation(t *testing.T) {
	srv, _ := newBranchTestFS(t, map[string][]string{"w1": {"main", "feature/login"}})
	mainRoot := t.TempDir()
	branchRoot := t.TempDir()
	store := workspace.NewFSStore(srv.URL, mainRoot)
	rt := &recordingRuntime{}
	mgr, err := NewManager(store, rt, &metrics.Metrics{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.SetMountRoot(mainRoot)

	// Without branchMountRoot, non-main branch is a 400 (not 500).
	c, _, err := mgr.Attach(context.Background(), "w1", "cpu.small", "feature/login")
	branchError(t, err, 400, "branch_mount_not_configured")
	if c != nil {
		t.Fatal("unexpected compute on unconfigured branch")
	}

	mgr.SetBranchMountRoot(branchRoot)
	for _, tc := range []struct {
		branch string
		want   string
	}{
		{"", path.Join(mainRoot, "w1")},
		{"main", path.Join(mainRoot, "w1")},
		{"feature/login", path.Join(branchRoot, "w1", url.PathEscape("feature/login"))},
	} {
		c, _, err := mgr.Attach(context.Background(), "w1", "cpu.small", tc.branch)
		if err != nil {
			t.Fatalf("branch %q attach: %v", tc.branch, err)
		}
		if c.Branch != normalizeBranch(tc.branch) || c.Info().Branch != normalizeBranch(tc.branch) {
			t.Fatalf("branch %q: Compute.Branch=%q Info.Branch=%q", tc.branch, c.Branch, c.Info().Branch)
		}
		got := rt.handles[c.ID].path
		if got != tc.want {
			t.Fatalf("branch %q source = %q, want %q", tc.branch, got, tc.want)
		}
		if _, err := mgr.Destroy(c.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Exact branch name match: "feature/login" must not match "feature".
	_, _, err = mgr.Attach(context.Background(), "w1", "cpu.small", "feature/login/extra")
	branchError(t, err, 404, "branch_not_found")
	_, _, err = mgr.Attach(context.Background(), "w1", "cpu.small", "feature")
	branchError(t, err, 404, "branch_not_found")
	if got := rt.handleCount(); got != 0 {
		t.Fatalf("leaked handles after failures: %d", got)
	}
}

func TestBranchMountLocalModeRejectsNonMain(t *testing.T) {
	store, err := workspace.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	rt := &recordingRuntime{}
	mgr, err := NewManager(store, rt, &metrics.Metrics{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.SetBranchMountRoot(t.TempDir())
	_, _, err = mgr.Attach(context.Background(), "w1", "cpu.small", "feature/login")
	branchError(t, err, 400, "branch_mount_not_configured")
}

func TestBranchMountFSHTTPErrorNotMasked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/workspaces/w1" {
			_, _ = w.Write([]byte(`{"id":"w1","generation":1,"created_at":1}`))
			return
		}
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":"boom","code":"internal_error"}`))
	}))
	defer srv.Close()
	mainRoot, branchRoot := t.TempDir(), t.TempDir()
	mgr, err := NewManager(workspace.NewFSStore(srv.URL, mainRoot), &recordingRuntime{}, &metrics.Metrics{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.SetMountRoot(mainRoot)
	mgr.SetBranchMountRoot(branchRoot)
	_, _, err = mgr.Attach(context.Background(), "w1", "cpu.small", "feature/login")
	branchError(t, err, 500, "internal_error")
}

func TestAttachRejectsDeletedBranchBeforeHotCache(t *testing.T) {
	var mu sync.Mutex
	branches := []string{"main", "feature/login"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/workspaces/w1":
			_, _ = w.Write([]byte(`{"id":"w1","generation":1,"created_at":1}`))
		case "/v1/workspaces/w1/branches":
			mu.Lock()
			list := append([]string(nil), branches...)
			mu.Unlock()
			items := make([]map[string]string, 0, len(list))
			for _, name := range list {
				items = append(items, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"branches": items})
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"not found","code":"workspace_not_found"}`))
		}
	}))
	defer srv.Close()

	mainRoot, branchRoot := t.TempDir(), t.TempDir()
	rt := &recordingRuntime{}
	mgr, err := NewManager(workspace.NewFSStore(srv.URL, mainRoot), rt, &metrics.Metrics{}, map[string]int{"cpu.small": 3})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.SetMountRoot(mainRoot)
	mgr.SetBranchMountRoot(branchRoot)
	if !mgr.WarmUp(5 * time.Second) {
		t.Fatal("warm up timed out")
	}

	// Warm the hot view for feature/login, then delete the branch in FS.
	first, _, err := mgr.Attach(context.Background(), "w1", "cpu.small", "feature/login")
	if err != nil {
		t.Fatal(err)
	}
	if !mgr.WaitHot("w1", "cpu.small", "feature/login", 5*time.Second) {
		t.Fatal("hot view not ready")
	}
	if _, err := mgr.Destroy(first.ID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	branches = []string{"main"}
	mu.Unlock()

	before := rt.handleCount()
	_, _, err = mgr.Attach(context.Background(), "w1", "cpu.small", "feature/login")
	branchError(t, err, 404, "branch_not_found")
	if got := rt.handleCount(); got != before {
		t.Fatalf("deleted branch must not acquire a hot handle, before=%d after=%d", before, got)
	}
	computes := mgr.ListComputes()
	for _, info := range computes {
		if info.State == "attached" {
			t.Fatalf("unexpected attached compute: %+v", info)
		}
	}
}

func TestExecRequestBranchResponse(t *testing.T) {
	srv, _ := newBranchTestFS(t, map[string][]string{"w1": {"main", "feature/login"}})
	mainRoot, branchRoot := t.TempDir(), t.TempDir()
	rt := &recordingRuntime{}
	mgr, err := NewManager(workspace.NewFSStore(srv.URL, mainRoot), rt, &metrics.Metrics{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.SetMountRoot(mainRoot)
	mgr.SetBranchMountRoot(branchRoot)

	resp, err := mgr.ExecRequest(context.Background(), "w1", "feature/login", "true", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Branch != "feature/login" {
		t.Fatalf("ExecResponse.Branch = %q, want feature/login", resp.Branch)
	}
	want := path.Join(branchRoot, "w1", url.PathEscape("feature/login"))
	found := false
	for _, p := range rt.attachedPaths() {
		if strings.EqualFold(p, want) {
			found = true
		}
	}
	if !found {
		t.Fatalf("attached paths %v do not include %q", rt.attachedPaths(), want)
	}
}
