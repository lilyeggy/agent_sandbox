package compute

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/models"
	"agent-sandbox/internal/pool"
	"agent-sandbox/internal/runtime"
	"agent-sandbox/internal/workspace"
)

type Compute struct {
	ID              string
	Spec            models.Spec
	Handle          runtime.Handle
	State           string // attached | detaching | detached | destroyed
	WorkspaceID     string
	Branch          string
	AttachMs        float64
	WarmHit         bool
	AttachBreakdown map[string]float64
	CreatedAt       float64
}

type ComputeInfo struct {
	ID              string             `json:"id"`
	Spec            string             `json:"spec"`
	VCPU            int                `json:"vcpu"`
	MemMB           int                `json:"mem_mb"`
	Kind            string             `json:"kind"`
	State           string             `json:"state"`
	WorkspaceID     string             `json:"workspace_id"`
	Branch          string             `json:"branch"`
	AttachMs        float64            `json:"attach_ms"`
	WarmHit         bool               `json:"warm_hit"`
	AttachBreakdown map[string]float64 `json:"attach_breakdown"`
	PID             int                `json:"pid"`
	CreatedAt       float64            `json:"created_at"`
}

func (c *Compute) Info() ComputeInfo {
	pid := 0
	if c.Handle != nil {
		pid = c.Handle.PID()
	}
	bd := c.AttachBreakdown
	if bd == nil {
		bd = map[string]float64{}
	}
	return ComputeInfo{
		ID:              c.ID,
		Spec:            c.Spec.Name,
		VCPU:            c.Spec.VCPU,
		MemMB:           c.Spec.MemMB,
		Kind:            c.Spec.Kind,
		State:           c.State,
		WorkspaceID:     c.WorkspaceID,
		Branch:          normalizeBranch(c.Branch),
		AttachMs:        c.AttachMs,
		WarmHit:         c.WarmHit,
		AttachBreakdown: bd,
		PID:             pid,
		CreatedAt:       c.CreatedAt,
	}
}

type AttachMeta struct {
	AttachMs  float64            `json:"attach_ms"`
	WarmHit   bool               `json:"warm_hit"`
	Breakdown map[string]float64 `json:"attach_breakdown"`
}

type ExecTimings struct {
	StartedMs     *float64
	FirstOutputMs *float64
	ExecMs        float64
	WallMs        float64
	EndedAt       time.Time
}

type Latency struct {
	AttachMs      float64  `json:"attach_ms"`
	FirstOutputMs *float64 `json:"first_output_ms"`
	ExecMs        float64  `json:"exec_ms"`
	HandoffMs     *float64 `json:"handoff_ms,omitempty"`
	WallMs        float64  `json:"wall_ms"`
}

type ExecResponse struct {
	Workspace       string             `json:"workspace"`
	Spec            string             `json:"spec"`
	Branch          string             `json:"branch"`
	Stdout          string             `json:"stdout"`
	Stderr          string             `json:"stderr"`
	ExitCode        int                `json:"exit_code"`
	TimedOut        bool               `json:"timed_out"`
	Truncated       bool               `json:"truncated"`
	ComputeID       string             `json:"compute_id"`
	Attached        bool               `json:"attached"`
	WarmHit         bool               `json:"warm_hit"`
	AttachBreakdown map[string]float64 `json:"attach_breakdown"`
	Latency         Latency            `json:"latency"`
}

type DetachInfo struct {
	ComputeID   string  `json:"compute_id"`
	State       string  `json:"state"`
	WorkspaceID string  `json:"workspace_id"`
	HandoffMs   float64 `json:"handoff_ms"`
}

type Manager struct {
	store   *workspace.Store
	rt      runtime.Runtime
	metrics *metrics.Metrics
	pool    *pool.WarmPool

	mu       sync.RWMutex
	computes map[string]*Compute
	closed   bool

	// mountRoot is the host directory where an external FS exposes each
	// workspace as <mountRoot>/<workspaceID>. Empty means local-directory
	// mode, where mountSource returns ws.Path.
	mountRoot string
	// branchMountRoot is the host directory of agentfsd --fuse-branch-root,
	// exposing <branchMountRoot>/<workspaceID>/<url.PathEscape(branch)>.
	branchMountRoot string
}

func normalizeBranch(branch string) string {
	if branch == "" {
		return "main"
	}
	return branch
}

// SetMountRoot configures the host mount root for external-FS mode. It must
// be called before serving requests.
func (m *Manager) SetMountRoot(root string) {
	m.mu.Lock()
	m.mountRoot = root
	m.mu.Unlock()
}

// SetBranchMountRoot configures the host root of the AgentFS branch FUSE mount.
// It must be called before serving requests.
func (m *Manager) SetBranchMountRoot(root string) {
	m.mu.Lock()
	m.branchMountRoot = root
	m.mu.Unlock()
}

// mountSourceForBranch resolves the host directory virtiofsd should share for
// ws on branch, checking that non-main branches are configured and exist in FS.
func (m *Manager) mountSourceForBranch(ctx context.Context, ws *workspace.Workspace, branch string) (string, error) {
	branch = normalizeBranch(branch)
	m.mu.RLock()
	root := m.mountRoot
	branchRoot := m.branchMountRoot
	m.mu.RUnlock()
	if branch == "main" {
		if root != "" {
			return path.Join(root, ws.ID), nil
		}
		return ws.Path, nil
	}
	if root == "" || branchRoot == "" || m.store == nil || !m.store.IsFS() {
		return "", apierr.New(400, "branch_mount_not_configured",
			"branch mounts require -fs-url, -mount-root and -branch-mount-root")
	}
	exists, err := m.store.BranchExists(ctx, ws.ID, branch)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", apierr.Newf(404, "branch_not_found", "branch not found: %s", branch)
	}
	return path.Join(branchRoot, ws.ID, url.PathEscape(branch)), nil
}

func NewManager(store *workspace.Store, rt runtime.Runtime, m *metrics.Metrics, warmPoolSizes map[string]int) (*Manager, error) {
	if m == nil {
		m = &metrics.Metrics{}
	}
	var wp *pool.WarmPool
	if len(warmPoolSizes) > 0 {
		var err error
		wp, err = pool.New(rt, warmPoolSizes)
		if err != nil {
			return nil, err
		}
	}
	mgr := &Manager{
		store:    store,
		rt:       rt,
		metrics:  m,
		pool:     wp,
		computes: map[string]*Compute{},
	}
	if wp != nil {
		// The pool keys hot views by (spec, workspaceID, branch); it resolves
		// the host directory to share lazily through the manager so the pool
		// itself stays independent of storage paths.
		wp.SetPathResolver(func(workspaceID, branch string) (string, error) {
			ws, err := store.Get(workspaceID)
			if err != nil {
				return "", err
			}
			return mgr.mountSourceForBranch(context.Background(), ws, branch)
		})
	}
	return mgr, nil
}

func (m *Manager) RuntimeName() string { return m.rt.Name() }

func (m *Manager) PoolStatus() map[string]pool.SlotStatus {
	if m.pool == nil {
		return map[string]pool.SlotStatus{}
	}
	return m.pool.Status()
}

func (m *Manager) WarmUp(timeout time.Duration) bool {
	if m.pool == nil {
		return true
	}
	return m.pool.WaitReady(timeout)
}

// HasAttachedWorkspace reports whether workspaceID still has a compute that is
// attached or detaching. Deleting a workspace in that state is refused.
func (m *Manager) HasAttachedWorkspace(workspaceID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.computes {
		if c.WorkspaceID == workspaceID && (c.State == "attached" || c.State == "detaching") {
			return true
		}
	}
	return false
}

// EvictHotWorkspace drops cached hot views (pre-attached VMs) for workspaceID
// and destroys them. It is called before deleting a workspace so no cached VM
// keeps a mount of a deleted directory.
func (m *Manager) EvictHotWorkspace(workspaceID string) {
	m.mu.RLock()
	wp := m.pool
	m.mu.RUnlock()
	if wp != nil {
		wp.EvictWorkspace(workspaceID)
	}
}

// WaitHot blocks until a pre-attached ("hot") view for (workspace, branch) is ready.
func (m *Manager) WaitHot(workspaceID, specName, branch string, timeout time.Duration) bool {
	if m.pool == nil {
		return false
	}
	if specName == "" {
		specName = models.DefaultSpec
	}
	ws, err := m.store.Get(workspaceID)
	if err != nil {
		return false
	}
	return m.pool.WaitHot(specName, ws.ID, branch, timeout)
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func msBetween(t0, t1 time.Time) float64 {
	d := t1.Sub(t0)
	if d < 0 {
		d = 0
	}
	return round2(float64(d) / float64(time.Millisecond))
}

func ptr(v float64) *float64 { return &v }

func newID(prefix string) string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return prefix + fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b)
}

func normalizeArgv(command string, argv []string) ([]string, error) {
	if len(argv) > 0 {
		out := make([]string, len(argv))
		copy(out, argv)
		return out, nil
	}
	if strings.TrimSpace(command) != "" {
		return []string{"/bin/bash", "-lc", command}, nil
	}
	return nil, apierr.New(400, "bad_request", "'cmd' or 'argv' is required")
}

func (m *Manager) Attach(ctx context.Context, workspaceID, specName, branch string) (*Compute, AttachMeta, error) {
	t0 := time.Now()
	branch = normalizeBranch(branch)
	if specName == "" {
		specName = models.DefaultSpec
	}
	spec, ok := models.Specs[specName]
	if !ok {
		return nil, AttachMeta{}, apierr.Newf(501, "unsupported_spec", "unknown spec: %s", specName)
	}
	if spec.Kind != "cpu" {
		return nil, AttachMeta{}, apierr.Newf(501, "unsupported_spec", "spec %q (kind=%s) is not supported in v1; only CPU microVMs are implemented", specName, spec.Kind)
	}
	ws, err := m.store.Get(workspaceID)
	if err != nil {
		return nil, AttachMeta{}, err
	}
	// Validate the branch before touching the hot cache so a deleted branch can
	// never hit a stale hot view.
	workspacePath, err := m.mountSourceForBranch(ctx, ws, branch)
	if err != nil {
		return nil, AttachMeta{}, err
	}

	computeID := newID("cmp_")
	var handle runtime.Handle
	warmHit := false
	var breakdown map[string]float64

	// Fast path: a hot view already has virtiofsd running and /workspace
	// mounted inside a pre-booted VM. Acquiring it is just a map lookup.
	if m.pool != nil {
		if h, bd, ok := m.pool.AcquireHot(specName, ws.ID, branch); ok {
			handle = h
			breakdown = bd
			warmHit = true
		}
	}
	if handle == nil && m.pool != nil {
		if h, ok := m.pool.Acquire(specName); ok {
			handle = h
			warmHit = true
		}
	}
	if handle == nil {
		handle, err = m.rt.StartIdle(ctx, computeID, spec)
		if err != nil {
			return nil, AttachMeta{}, apierr.New(500, "worker_error", err.Error())
		}
	}
	if handle.ComputeID() != "" {
		computeID = handle.ComputeID()
	}
	if breakdown == nil {
		breakdown, err = m.rt.AttachWorkspace(ctx, handle, ws.ID, workspacePath)
		if err != nil {
			_ = handle.Destroy()
			return nil, AttachMeta{}, apierr.New(500, "worker_error", err.Error())
		}
	}
	if breakdown == nil {
		breakdown = map[string]float64{}
	}
	tReady := time.Now()
	c := &Compute{
		ID:              computeID,
		Spec:            spec,
		Handle:          handle,
		State:           "attached",
		WorkspaceID:     workspaceID,
		Branch:          branch,
		AttachMs:        msBetween(t0, tReady),
		WarmHit:         warmHit,
		AttachBreakdown: breakdown,
		CreatedAt:       float64(time.Now().UnixNano()) / 1e9,
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = handle.Destroy()
		return nil, AttachMeta{}, apierr.New(503, "server_closed", "sandboxd is shutting down")
	}
	m.computes[computeID] = c
	m.mu.Unlock()
	// Refill the hot cache in the background while this compute runs.
	if m.pool != nil {
		m.pool.EnsureHot(specName, ws.ID, branch)
	}
	return c, AttachMeta{AttachMs: c.AttachMs, WarmHit: warmHit, Breakdown: breakdown}, nil
}

func (m *Manager) ExecOn(ctx context.Context, computeID, command string, argv []string, cwd string, env map[string]string, timeout *time.Duration, maxOutputBytes *int) (runtime.ExecResult, ExecTimings, error) {
	argvNorm, err := normalizeArgv(command, argv)
	if err != nil {
		return runtime.ExecResult{}, ExecTimings{}, err
	}
	m.mu.RLock()
	c, ok := m.computes[computeID]
	if !ok {
		m.mu.RUnlock()
		return runtime.ExecResult{}, ExecTimings{}, apierr.Newf(404, "compute_not_found", "compute not found: %s", computeID)
	}
	if c.State != "attached" || c.Handle == nil {
		state := c.State
		m.mu.RUnlock()
		return runtime.ExecResult{}, ExecTimings{}, apierr.Newf(409, "compute_state_error", "compute %s is %s, not attached", computeID, state)
	}
	handle := c.Handle
	m.mu.RUnlock()

	tExec := time.Now()
	execID := newID("ex_")
	res, err := handle.Exec(ctx, execID, argvNorm, runtime.ExecOptions{
		Cwd:            cwd,
		Env:            env,
		Timeout:        timeout,
		MaxOutputBytes: maxOutputBytes,
	})
	if err != nil {
		return runtime.ExecResult{}, ExecTimings{}, apierr.New(500, "worker_error", err.Error())
	}
	tRes := time.Now()
	started := res.StartedAt
	if started.IsZero() {
		started = tExec
	}
	ended := res.EndedAt
	if ended.IsZero() {
		ended = tRes
	}
	timings := ExecTimings{
		StartedMs: ptr(msBetween(tExec, started)),
		ExecMs:    msBetween(tExec, ended),
		WallMs:    msBetween(tExec, tRes),
		EndedAt:   ended,
	}
	if !res.FirstOutputAt.IsZero() {
		timings.FirstOutputMs = ptr(msBetween(tExec, res.FirstOutputAt))
	}
	return res, timings, nil
}

func (m *Manager) Detach(computeID string, endedAt *time.Time) (DetachInfo, error) {
	m.mu.Lock()
	c, ok := m.computes[computeID]
	if !ok {
		m.mu.Unlock()
		return DetachInfo{}, apierr.Newf(404, "compute_not_found", "compute not found: %s", computeID)
	}
	if c.State != "attached" {
		state := c.State
		m.mu.Unlock()
		return DetachInfo{}, apierr.Newf(409, "compute_state_error", "compute %s is %s, not attached", computeID, state)
	}
	c.State = "detaching"
	handle := c.Handle
	c.Handle = nil
	m.mu.Unlock()

	t0 := time.Now()
	if handle != nil {
		_ = handle.Destroy()
	}
	t1 := time.Now()
	m.mu.Lock()
	c.State = "detached"
	m.mu.Unlock()

	ref := t0
	if endedAt != nil {
		ref = *endedAt
	}
	return DetachInfo{
		ComputeID:   computeID,
		State:       "detached",
		WorkspaceID: c.WorkspaceID,
		HandoffMs:   msBetween(ref, t1),
	}, nil
}

func (m *Manager) Destroy(computeID string) (map[string]any, error) {
	m.mu.Lock()
	c, ok := m.computes[computeID]
	if !ok {
		m.mu.Unlock()
		return nil, apierr.Newf(404, "compute_not_found", "compute not found: %s", computeID)
	}
	handle := c.Handle
	c.Handle = nil
	c.State = "destroyed"
	m.mu.Unlock()
	if handle != nil {
		_ = handle.Destroy()
	}
	return map[string]any{"compute_id": computeID, "state": "destroyed"}, nil
}

func (m *Manager) ExecRequest(ctx context.Context, workspaceID, branch, command string, argv []string, specName string, keep bool, cwd string, env map[string]string, timeout *time.Duration, maxOutputBytes *int, t0 time.Time) (ExecResponse, error) {
	if t0.IsZero() {
		t0 = time.Now()
	}
	branch = normalizeBranch(branch)
	if specName == "" {
		specName = models.DefaultSpec
	}
	if _, err := normalizeArgv(command, argv); err != nil {
		return ExecResponse{}, err
	}
	c, meta, err := m.Attach(ctx, workspaceID, specName, branch)
	if err != nil {
		return ExecResponse{}, err
	}
	res, timings, err := m.ExecOn(ctx, c.ID, command, argv, cwd, env, timeout, maxOutputBytes)
	if err != nil {
		_, _ = m.Destroy(c.ID)
		return ExecResponse{}, err
	}

	var cmdAny any = command
	if len(argv) > 0 {
		cmdAny = argv
	}
	rec := metrics.Record{
		Workspace:       workspaceID,
		Spec:            specName,
		Command:         cmdAny,
		ComputeID:       c.ID,
		WarmHit:         meta.WarmHit,
		AttachBreakdown: meta.Breakdown,
		AttachMs:        ptr(meta.AttachMs),
		FirstOutputMs:   timings.FirstOutputMs,
		ExecMs:          ptr(timings.ExecMs),
		ExitCode:        res.ExitCode,
		TimedOut:        res.TimedOut,
		Truncated:       res.Truncated,
	}

	resp := ExecResponse{
		Workspace:       workspaceID,
		Spec:            specName,
		Branch:          branch,
		Stdout:          res.Stdout,
		Stderr:          res.Stderr,
		ExitCode:        res.ExitCode,
		TimedOut:        res.TimedOut,
		Truncated:       res.Truncated,
		ComputeID:       c.ID,
		WarmHit:         meta.WarmHit,
		AttachBreakdown: meta.Breakdown,
	}

	if keep {
		wall := msBetween(t0, time.Now())
		rec.Kept = true
		rec.WallMs = ptr(wall)
		m.metrics.Add(rec)
		resp.Attached = true
		resp.Latency = Latency{
			AttachMs:      meta.AttachMs,
			FirstOutputMs: timings.FirstOutputMs,
			ExecMs:        timings.ExecMs,
			WallMs:        wall,
		}
		return resp, nil
	}

	det, err := m.Detach(c.ID, &timings.EndedAt)
	if err != nil {
		return ExecResponse{}, err
	}
	wall := msBetween(t0, time.Now())
	rec.Kept = false
	rec.HandoffMs = ptr(det.HandoffMs)
	rec.WallMs = ptr(wall)
	m.metrics.Add(rec)
	resp.Attached = false
	resp.Latency = Latency{
		AttachMs:      meta.AttachMs,
		FirstOutputMs: timings.FirstOutputMs,
		ExecMs:        timings.ExecMs,
		HandoffMs:     ptr(det.HandoffMs),
		WallMs:        wall,
	}
	return resp, nil
}

func (m *Manager) ListComputes() []ComputeInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ComputeInfo, 0, len(m.computes))
	for _, c := range m.computes {
		out = append(out, c.Info())
	}
	return out
}

func (m *Manager) GetCompute(computeID string) (ComputeInfo, error) {
	m.mu.RLock()
	c, ok := m.computes[computeID]
	m.mu.RUnlock()
	if !ok {
		return ComputeInfo{}, apierr.Newf(404, "compute_not_found", "compute not found: %s", computeID)
	}
	return c.Info(), nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	wp := m.pool
	m.pool = nil
	m.mu.Unlock()
	if wp != nil {
		wp.Close()
	}
	m.mu.Lock()
	var handles []runtime.Handle
	for _, c := range m.computes {
		if c.Handle != nil {
			handles = append(handles, c.Handle)
			c.Handle = nil
		}
		if c.State == "attached" {
			c.State = "destroyed"
		}
	}
	m.mu.Unlock()
	for _, h := range handles {
		_ = h.Destroy()
	}
}
