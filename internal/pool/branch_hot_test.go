package pool

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"agent-sandbox/internal/models"
	"agent-sandbox/internal/runtime"
)

type branchFakeRuntime struct {
	mu      sync.Mutex
	created int
	live    int
	paths   map[string]string
	handles map[string]*branchFakeHandle
}

type branchFakeHandle struct {
	id     string
	rt     *branchFakeRuntime
	path   string
	branch string
}

func (r *branchFakeRuntime) Name() string { return "branch-fake" }

func (r *branchFakeRuntime) StartIdle(_ context.Context, computeID string, _ models.Spec) (runtime.Handle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.created++
	r.live++
	h := &branchFakeHandle{id: computeID, rt: r}
	return h, nil
}

func (r *branchFakeRuntime) AttachWorkspace(_ context.Context, h runtime.Handle, workspaceID, workspacePath string) (map[string]float64, error) {
	bh, ok := h.(*branchFakeHandle)
	if !ok {
		return nil, fmt.Errorf("bad handle")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	bh.path = workspacePath
	if r.paths == nil {
		r.paths = map[string]string{}
	}
	r.paths[workspaceID+"/"+workspacePath] = workspacePath
	return map[string]float64{"fake_ms": 0.1}, nil
}

func (r *branchFakeRuntime) Start(ctx context.Context, computeID string, spec models.Spec, workspaceID, workspacePath string) (runtime.Handle, error) {
	h, err := r.StartIdle(ctx, computeID, spec)
	if err != nil {
		return nil, err
	}
	if _, err := r.AttachWorkspace(ctx, h, workspaceID, workspacePath); err != nil {
		_ = h.Destroy()
		return nil, err
	}
	return h, nil
}

func (h *branchFakeHandle) ComputeID() string { return h.id }
func (h *branchFakeHandle) PID() int          { return 1 }
func (h *branchFakeHandle) LastAttachTimings() map[string]float64 {
	return map[string]float64{}
}
func (h *branchFakeHandle) Exec(context.Context, string, []string, runtime.ExecOptions) (runtime.ExecResult, error) {
	return runtime.ExecResult{}, nil
}
func (h *branchFakeHandle) Destroy() error {
	h.rt.mu.Lock()
	defer h.rt.mu.Unlock()
	h.rt.live--
	return nil
}

func waitBranchHot(t *testing.T, p *WarmPool, key hotKey) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		n := len(p.hot[key])
		p.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("hot key %+v never became ready", key)
}

func TestHotViewBranchIsolation(t *testing.T) {
	rt := &branchFakeRuntime{}
	p, err := New(rt, map[string]int{"cpu.small": 3})
	if err != nil {
		t.Fatal(err)
	}
	p.retryDelay = 0
	var resMu sync.Mutex
	var resolutions []string
	p.SetPathResolver(func(workspaceID, branch string) (string, error) {
		resMu.Lock()
		resolutions = append(resolutions, workspaceID+"|"+branch)
		resMu.Unlock()
		return "/branch-root/" + workspaceID + "/" + branch, nil
	})
	defer p.Close()
	if !p.WaitReady(5 * time.Second) {
		t.Fatalf("warm up timeout: %+v", p.Status())
	}

	mainKey := makeHotKey("cpu.small", "w1", "main")
	emptyKey := makeHotKey("cpu.small", "w1", "")
	if mainKey != emptyKey {
		t.Fatal("empty branch and main must share the same hot key")
	}
	p.EnsureHot("cpu.small", "w1", "main")
	waitBranchHot(t, p, mainKey)

	if _, _, ok := p.AcquireHot("cpu.small", "w1", "feature/login"); ok {
		t.Fatal("main hot view must not satisfy feature/login")
	}
	h, _, ok := p.AcquireHot("cpu.small", "w1", "")
	if !ok {
		t.Fatal("empty branch should hit main hot view")
	}
	if h.(*branchFakeHandle).path != "/branch-root/w1/main" {
		t.Fatalf("resolved path = %q", h.(*branchFakeHandle).path)
	}
	_ = h.Destroy()

	p.EnsureHot("cpu.small", "w1", "feature/login")
	waitBranchHot(t, p, makeHotKey("cpu.small", "w1", "feature/login"))
	hb, _, ok := p.AcquireHot("cpu.small", "w1", "feature/login")
	if !ok {
		t.Fatal("feature/login hot view should be available")
	}
	if hb.(*branchFakeHandle).path != "/branch-root/w1/feature/login" {
		t.Fatalf("resolved path = %q", hb.(*branchFakeHandle).path)
	}
	_ = hb.Destroy()

	resMu.Lock()
	got := append([]string(nil), resolutions...)
	resMu.Unlock()
	foundMain, foundLogin := false, false
	for _, s := range got {
		if s == "w1|main" {
			foundMain = true
		}
		if s == "w1|feature/login" {
			foundLogin = true
		}
	}
	if !foundMain || !foundLogin {
		t.Fatalf("PathResolver did not receive (workspaceID, branch): %v", got)
	}
}

func TestEvictWorkspaceRemovesAllBranches(t *testing.T) {
	rt := &branchFakeRuntime{}
	p, err := New(rt, map[string]int{"cpu.small": 4})
	if err != nil {
		t.Fatal(err)
	}
	p.retryDelay = 0
	p.SetPathResolver(func(_, branch string) (string, error) { return "/root/" + branch, nil })
	defer p.Close()
	if !p.WaitReady(5 * time.Second) {
		t.Fatalf("warm up timeout: %+v", p.Status())
	}
	for _, branch := range []string{"main", "feature/login"} {
		p.EnsureHot("cpu.small", "w1", branch)
		waitBranchHot(t, p, makeHotKey("cpu.small", "w1", branch))
	}
	p.EnsureHot("cpu.small", "w2", "main")
	waitBranchHot(t, p, makeHotKey("cpu.small", "w2", "main"))

	p.EvictWorkspace("w1")
	for _, branch := range []string{"main", "feature/login"} {
		if _, _, ok := p.AcquireHot("cpu.small", "w1", branch); ok {
			t.Fatalf("branch %q hot view should have been evicted", branch)
		}
	}
	if _, _, ok := p.AcquireHot("cpu.small", "w2", "main"); !ok {
		t.Fatal("w2 hot view should be preserved")
	}
}
