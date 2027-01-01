package compute

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/runtime"
	"agent-sandbox/internal/workspace"
)

func realVMEnabled() bool { return os.Getenv("SANDBOXD_TEST_VM") == "1" }

// realVMWorkspace returns a workspace id unique per test. Local-mode tests use
// a fresh temp store, but in FS mode (SANDBOXD_TEST_FS_URL) the FS persists
// workspaces across tests, so reusing a fixed id would hit workspace_exists.
func realVMWorkspace(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("w1-%d", time.Now().UnixNano())
}

func realVMCreateWorkspace(t *testing.T, store *workspace.Store) string {
	t.Helper()
	ws := realVMWorkspace(t)
	if _, err := store.Create(ws); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Delete(ws); err != nil {
			t.Logf("cleanup delete workspace %s: %v", ws, err)
		}
	})
	return ws
}

func newRealVMManager(t *testing.T, warm map[string]int) (*Manager, *workspace.Store, string) {
	t.Helper()
	if !realVMEnabled() {
		t.Skip("set SANDBOXD_TEST_VM=1 on a KVM host to run real microVM tests")
	}
	root := os.Getenv("SANDBOXD_ROOT")
	if root == "" {
		abs, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		root = abs
	}
	// Optional FS mode for real-machine integration: point the manager at an
	// external FS (e.g. http://127.0.0.1:8790 with FUSE root /run/agentfs) so
	// the same VM mount path is exercised against the FS HTTP API.
	fsURL := os.Getenv("SANDBOXD_TEST_FS_URL")
	mountRoot := os.Getenv("SANDBOXD_TEST_MOUNT_ROOT")
	var store *workspace.Store
	var err error
	if fsURL != "" {
		if mountRoot == "" {
			mountRoot = "/run/agentfs"
		}
		store = workspace.NewFSStore(fsURL, mountRoot)
	} else {
		store, err = workspace.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
	}
	rt, err := runtime.NewCloudHypervisorRuntime(root)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, rt, &metrics.Metrics{}, warm)
	if err != nil {
		t.Fatal(err)
	}
	if fsURL != "" {
		mgr.SetMountRoot(mountRoot)
		if branchRoot := os.Getenv("SANDBOXD_TEST_BRANCH_MOUNT_ROOT"); branchRoot != "" {
			mgr.SetBranchMountRoot(branchRoot)
		}
	}
	t.Cleanup(func() {
		mgr.Close()
		runDir := rt.RunDir()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			entries, err := os.ReadDir(runDir)
			if err == nil && len(entries) == 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		entries, _ := os.ReadDir(runDir)
		if len(entries) != 0 {
			t.Errorf("run dir not empty after close: %v", entries)
		}
	})
	return mgr, store, rt.RunDir()
}

func TestRealVMOneShotVirtiofs(t *testing.T) {
	mgr, store, _ := newRealVMManager(t, nil)
	ws := realVMCreateWorkspace(t, store)
	if _, err := store.Write(ws, "plan.md", []byte("# Plan\n1. preprocess assets\n2. render frame 42\n")); err != nil {
		t.Fatal(err)
	}
	cmd := "cat plan.md; echo ---; grep ' /workspace ' /proc/mounts; echo 'frame 42 rendered' > progress.txt"
	resp, err := mgr.ExecRequest(context.Background(), ws, "", cmd, nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 0 || !strings.Contains(resp.Stdout, "preprocess assets") || !strings.Contains(resp.Stdout, "virtiofs") {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.Attached || resp.Latency.AttachMs <= 0 || resp.Latency.FirstOutputMs == nil || resp.Latency.HandoffMs == nil {
		t.Fatalf("resp latency = %+v", resp)
	}
	data, err := store.Read(ws, "progress.txt")
	if err != nil || strings.TrimSpace(string(data)) != "frame 42 rendered" {
		t.Fatalf("progress.txt = %q err=%v", data, err)
	}
	computes := mgr.ListComputes()
	if len(computes) != 1 || computes[0].State != "detached" {
		t.Fatalf("computes = %+v", computes)
	}
}

func TestRealVMMultiWriterAndConcurrentComputes(t *testing.T) {
	mgr, store, _ := newRealVMManager(t, nil)
	ws := realVMCreateWorkspace(t, store)
	a, _, err := mgr.Attach(context.Background(), ws, "cpu.small", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(ws, "external.txt", []byte("external edit")); err != nil {
		t.Fatal(err)
	}
	r, _, err := mgr.ExecOn(context.Background(), a.ID, "cat external.txt", nil, "", nil, nil, nil)
	if err != nil || r.ExitCode != 0 || !strings.Contains(r.Stdout, "external edit") {
		t.Fatalf("A read external: %+v err=%v", r, err)
	}
	r, _, err = mgr.ExecOn(context.Background(), a.ID, "echo from-vm > vm.txt && cat vm.txt", nil, "", nil, nil, nil)
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("A write vm.txt: %+v err=%v", r, err)
	}
	data, err := store.Read(ws, "vm.txt")
	if err != nil || strings.TrimSpace(string(data)) != "from-vm" {
		t.Fatalf("API read vm.txt = %q err=%v", data, err)
	}
	b, _, err := mgr.Attach(context.Background(), ws, "cpu.large", "")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID {
		t.Fatal("compute ids should differ")
	}
	r, _, err = mgr.ExecOn(context.Background(), b.ID, "cat external.txt vm.txt", nil, "", nil, nil, nil)
	if err != nil || r.ExitCode != 0 || !strings.Contains(r.Stdout, "external edit") || !strings.Contains(r.Stdout, "from-vm") {
		t.Fatalf("B read: %+v err=%v", r, err)
	}
	if _, err := mgr.Detach(a.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Detach(b.ID, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range mgr.ListComputes() {
		if c.State != "detached" {
			t.Fatalf("compute state = %+v", c)
		}
	}
}

func TestRealVMWarmPoolHitAndReplenish(t *testing.T) {
	mgr, store, _ := newRealVMManager(t, map[string]int{"cpu.small": 2})
	ws := realVMCreateWorkspace(t, store)
	if _, err := store.Write(ws, "plan.md", []byte("# Plan\n1. preprocess assets\n")); err != nil {
		t.Fatal(err)
	}
	if !mgr.WarmUp(30 * time.Second) {
		t.Fatal("warm up timed out")
	}
	if st := mgr.PoolStatus()["cpu.small"]; st.Idle != 2 {
		t.Fatalf("pool status = %+v", st)
	}
	resp, err := mgr.ExecRequest(context.Background(), ws, "", "cat plan.md", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 0 || !strings.Contains(resp.Stdout, "preprocess assets") {
		t.Fatalf("resp = %+v", resp)
	}
	if !resp.WarmHit {
		t.Fatal("expected warm hit")
	}
	if resp.Latency.AttachMs >= 400 {
		t.Fatalf("warm attach too slow: %vms", resp.Latency.AttachMs)
	}
	for _, key := range []string{"virtiofsd_ms", "hotplug_ms", "mount_ms"} {
		if _, ok := resp.AttachBreakdown[key]; !ok {
			t.Fatalf("missing attach breakdown %q: %+v", key, resp.AttachBreakdown)
		}
	}
	if !mgr.WarmUp(30 * time.Second) {
		t.Fatal("replenish timed out")
	}
	if st := mgr.PoolStatus()["cpu.small"]; st.Idle != 2 {
		t.Fatalf("pool after replenish = %+v", st)
	}
	resp2, err := mgr.ExecRequest(context.Background(), ws, "", "cat plan.md", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !resp2.WarmHit {
		t.Fatal("expected second warm hit")
	}
}

func TestRealVMHotPoolAttach(t *testing.T) {
	mgr, store, _ := newRealVMManager(t, map[string]int{"cpu.small": 3})
	ws := realVMCreateWorkspace(t, store)
	if _, err := store.Write(ws, "plan.md", []byte("# Plan\n1. preprocess assets\n")); err != nil {
		t.Fatal(err)
	}
	if !mgr.WarmUp(30 * time.Second) {
		t.Fatal("warm up timed out")
	}
	// First attach uses the generic warm pool and schedules a hot view in the background.
	first, err := mgr.ExecRequest(context.Background(), ws, "", "cat plan.md", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !first.WarmHit {
		t.Fatal("expected generic warm hit on first attach")
	}
	if !mgr.WaitHot(ws, "cpu.small", "", 10*time.Second) {
		t.Fatalf("hot view not ready: %+v", mgr.PoolStatus())
	}
	second, err := mgr.ExecRequest(context.Background(), ws, "", "cat plan.md", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if second.ExitCode != 0 || !strings.Contains(second.Stdout, "preprocess assets") {
		t.Fatalf("second resp = %+v", second)
	}
	if !second.WarmHit {
		t.Fatal("expected hot warm hit")
	}
	if second.Latency.AttachMs >= 5 {
		t.Fatalf("hot attach too slow: %vms", second.Latency.AttachMs)
	}
	for _, key := range []string{"virtiofsd_ms", "hotplug_ms", "mount_ms"} {
		if _, ok := second.AttachBreakdown[key]; !ok {
			t.Fatalf("missing attach breakdown %q: %+v", key, second.AttachBreakdown)
		}
	}
}

func TestRealVMBurstOverPoolFallsBackToCold(t *testing.T) {
	mgr, store, _ := newRealVMManager(t, map[string]int{"cpu.small": 2})
	ws := realVMCreateWorkspace(t, store)
	if !mgr.WarmUp(30 * time.Second) {
		t.Fatal("warm up timed out")
	}
	results := make([]ExecResponse, 4)
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = mgr.ExecRequest(context.Background(), ws, "", "echo ok", nil, "", false, "", nil, nil, nil, time.Time{})
		}(i)
	}
	wg.Wait()
	warmHits := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("exec %d: %v", i, errs[i])
		}
		if results[i].ExitCode != 0 {
			t.Fatalf("exec %d exit=%d", i, results[i].ExitCode)
		}
		if results[i].WarmHit {
			warmHits++
		}
	}
	if warmHits != 2 {
		t.Fatalf("warm hits = %d, want 2", warmHits)
	}
}

func TestRealVMGPURejectedAndTimeout(t *testing.T) {
	mgr, store, _ := newRealVMManager(t, nil)
	ws := realVMCreateWorkspace(t, store)
	_, err := mgr.ExecRequest(context.Background(), ws, "", "echo hi", nil, "gpu.render", false, "", nil, nil, nil, time.Time{})
	var ae *apierr.Error
	if !errors.As(err, &ae) || ae.Status != 501 {
		t.Fatalf("gpu error = %v", err)
	}
	timeout := 200 * time.Millisecond
	timed, err := mgr.ExecRequest(context.Background(), ws, "", "sleep 5", nil, "", false, "", nil, &timeout, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !timed.TimedOut || timed.Attached {
		t.Fatalf("timeout resp = %+v", timed)
	}
}

// TestRealVMFSAgentStateReadonly checks the external-FS readonly_prefixes contract
// end to end through FUSE + virtiofsd: guest writes to /workspace/.agent fail with
// EROFS, while writes through the FS /state API are immediately visible in guest.
func TestRealVMFSAgentStateReadonly(t *testing.T) {
	if os.Getenv("SANDBOXD_TEST_FS_URL") == "" {
		t.Skip("set SANDBOXD_TEST_FS_URL to run external-FS readonly state test")
	}
	mgr, store, _ := newRealVMManager(t, nil)
	ws := realVMCreateWorkspace(t, store)
	ctx := context.Background()

	st, err := store.PutState(ws, map[string]any{"phase": "planning", "marker": "api-put-1"}, workspace.StateWriteOptions{IfNoneMatch: "*"})
	if err != nil || !st.Exists || st.ETag == "" {
		t.Fatalf("initial PutState: st=%+v err=%v", st, err)
	}
	if _, err := store.Write(ws, ".agent/state.json", []byte(`{"phase":"file-api"}`)); err == nil {
		t.Fatal("generic file API write to readonly .agent unexpectedly succeeded")
	} else {
		var ae *apierr.Error
		if !errors.As(err, &ae) || ae.Status != 403 || ae.Code != "readonly_prefix" {
			t.Fatalf("generic file API state write err = %v, want 403 readonly_prefix", err)
		}
	}

	h, _, err := mgr.Attach(ctx, ws, "cpu.small", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := mgr.Detach(h.ID, nil); err != nil {
			t.Errorf("detach: %v", err)
		}
	}()

	run := func(cmd string) (exit int, stdout, stderr string) {
		t.Helper()
		r, _, err := mgr.ExecOn(ctx, h.ID, cmd, nil, "", nil, nil, nil)
		if err != nil {
			t.Fatalf("exec %q: %v", cmd, err)
		}
		return r.ExitCode, r.Stdout, r.Stderr
	}

	exit, stdout, stderr := run(`cat /workspace/.agent/state.json`)
	if exit != 0 || !strings.Contains(stdout, `"marker":"api-put-1"`) {
		t.Fatalf("guest read initial state: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}

	exit, _, stderr = run(`echo '{"phase":"guest-overwrite"}' > /workspace/.agent/state.json`)
	if exit == 0 || !strings.Contains(stderr, "Read-only file system") {
		t.Fatalf("guest write to .agent/state.json should fail with EROFS: exit=%d stderr=%q", exit, stderr)
	}

	got, err := store.GetState(ws)
	if err != nil || got.State["marker"] != "api-put-1" {
		t.Fatalf("state changed after failed guest write: %+v err=%v", got, err)
	}

	patched, err := store.PatchState(ws, map[string]any{"phase": "done", "marker": "api-patch-2"}, workspace.StateWriteOptions{IfMatch: got.ETag})
	if err != nil || patched.ETag == "" || patched.ETag == got.ETag {
		t.Fatalf("API PatchState: st=%+v err=%v", patched, err)
	}
	exit, stdout, stderr = run(`cat /workspace/.agent/state.json`)
	if exit != 0 || !strings.Contains(stdout, `"marker":"api-patch-2"`) || !strings.Contains(stdout, `"phase":"done"`) {
		t.Fatalf("guest read patched state: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
}
