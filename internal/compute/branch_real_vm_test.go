package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
)

type branchRealFS struct {
	baseURL string
	client  *http.Client
}

func newBranchRealFS(t *testing.T) *branchRealFS {
	t.Helper()
	fsURL := os.Getenv("SANDBOXD_TEST_FS_URL")
	if fsURL == "" {
		t.Skip("set SANDBOXD_TEST_FS_URL and SANDBOXD_TEST_BRANCH_MOUNT_ROOT to run branch KVM tests")
	}
	if os.Getenv("SANDBOXD_TEST_BRANCH_MOUNT_ROOT") == "" {
		t.Skip("set SANDBOXD_TEST_BRANCH_MOUNT_ROOT to run branch KVM tests")
	}
	return &branchRealFS{baseURL: strings.TrimRight(fsURL, "/"), client: &http.Client{Timeout: 15 * time.Second}}
}

func (f *branchRealFS) do(method, path string, body []byte, contentType string) (int, []byte, error) {
	req, err := http.NewRequest(method, f.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func (f *branchRealFS) createWorkspace(t *testing.T) string {
	t.Helper()
	id := fmt.Sprintf("br-%d", time.Now().UnixNano())
	payload, err := json.Marshal(map[string]any{
		"id":                id,
		"readonly_prefixes": []string{"/.agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data, err := f.do(http.MethodPost, "/v1/workspaces", payload, "application/json")
	if err != nil || status != 200 {
		t.Fatalf("create workspace %s: status=%d body=%s err=%v", id, status, data, err)
	}
	t.Cleanup(func() {
		st, _, err := f.do(http.MethodDelete, "/v1/workspaces/"+id, nil, "")
		if err != nil || st != 200 {
			t.Logf("cleanup delete workspace %s: status=%d err=%v", id, st, err)
		}
	})
	return id
}

func (f *branchRealFS) createBranch(t *testing.T, id, name, from string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"name": name, "from": from})
	status, data, err := f.do(http.MethodPost, "/v1/workspaces/"+id+"/branches", payload, "application/json")
	if err != nil || status != 200 {
		t.Fatalf("create branch %s: status=%d body=%s err=%v", name, status, data, err)
	}
}

func (f *branchRealFS) putFile(t *testing.T, id, branch, rel, content string) {
	t.Helper()
	q := url.Values{"path": {rel}}
	if branch != "" {
		q.Set("branch", branch)
	}
	status, data, err := f.do(http.MethodPut, "/v1/workspaces/"+id+"/file?"+q.Encode(), []byte(content), "application/octet-stream")
	if err != nil || status != 200 {
		t.Fatalf("put file %s branch=%s: status=%d body=%s err=%v", rel, branch, status, data, err)
	}
}

func (f *branchRealFS) putState(t *testing.T, id, branch, stateJSON string) {
	t.Helper()
	q := url.Values{}
	if branch != "" {
		q.Set("branch", branch)
	}
	p := "/v1/workspaces/" + id + "/state"
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	status, data, err := f.do(http.MethodPut, p, []byte(stateJSON), "application/json")
	if err != nil || status != 200 {
		t.Fatalf("put state branch=%s: status=%d body=%s err=%v", branch, status, data, err)
	}
}

func (f *branchRealFS) read(t *testing.T, id, branch, rel string) (int, string) {
	t.Helper()
	q := url.Values{"path": {rel}}
	if branch != "" {
		q.Set("branch", branch)
	}
	status, data, err := f.do(http.MethodGet, "/v1/workspaces/"+id+"/read?"+q.Encode(), nil, "")
	if err != nil {
		t.Fatalf("read %s branch=%s: %v", rel, branch, err)
	}
	return status, string(data)
}

func (f *branchRealFS) state(t *testing.T, id, branch string) (int, string) {
	t.Helper()
	q := url.Values{}
	if branch != "" {
		q.Set("branch", branch)
	}
	p := "/v1/workspaces/" + id + "/state"
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	status, data, err := f.do(http.MethodGet, p, nil, "")
	if err != nil {
		t.Fatalf("get state branch=%s: %v", branch, err)
	}
	return status, string(data)
}

func branchExec(t *testing.T, mgr *Manager, computeID, cmd string) (int, string, string) {
	t.Helper()
	r, _, err := mgr.ExecOn(context.Background(), computeID, cmd, nil, "", nil, nil, nil)
	if err != nil {
		t.Fatalf("exec %q: %v", cmd, err)
	}
	return r.ExitCode, r.Stdout, r.Stderr
}

func branchAttach(t *testing.T, mgr *Manager, ws, branch string) *Compute {
	t.Helper()
	c, _, err := mgr.Attach(context.Background(), ws, "cpu.small", branch)
	if err != nil {
		t.Fatalf("attach branch=%q: %v", branch, err)
	}
	return c
}

func branchDestroyAll(t *testing.T, mgr *Manager) {
	t.Helper()
	for _, info := range mgr.ListComputes() {
		if _, err := mgr.Destroy(info.ID); err != nil {
			t.Logf("destroy compute %s: %v", info.ID, err)
		}
	}
}

func TestRealVMBranchIsolationAndReadonly(t *testing.T) {
	fs := newBranchRealFS(t)
	mgr, _, runDir := newRealVMManager(t, nil)
	id := fs.createWorkspace(t)
	defer branchDestroyAll(t, mgr)

	const branch = "feature/login"
	fs.putFile(t, id, "main", "marker.txt", "from-main")
	fs.createBranch(t, id, branch, "main")
	fs.putFile(t, id, branch, "marker.txt", "from-branch-login")
	fs.putState(t, id, "main", `{"phase":"main-ready"}`)
	fs.putState(t, id, branch, `{"phase":"branch-ready"}`)

	c := branchAttach(t, mgr, id, branch)
	if c.Branch != branch || c.Info().Branch != branch {
		t.Fatalf("compute branch = %q info = %q, want %q", c.Branch, c.Info().Branch, branch)
	}

	exit, stdout, stderr := branchExec(t, mgr, c.ID, `cat /workspace/marker.txt; grep ' /workspace ' /proc/mounts`)
	if exit != 0 || !strings.Contains(stdout, "from-branch-login") || strings.Contains(stdout, "from-main") || !strings.Contains(stdout, "virtiofs") {
		t.Fatalf("guest branch marker/mounts: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}

	exit, _, stderr = branchExec(t, mgr, c.ID, `printf 'vm-branch-write' > /workspace/from-vm-branch.txt`)
	if exit != 0 {
		t.Fatalf("guest branch write new file: exit=%d stderr=%q", exit, stderr)
	}
	exit, _, stderr = branchExec(t, mgr, c.ID, `printf 'vm-overwrite' > /workspace/marker.txt`)
	if exit != 0 {
		t.Fatalf("guest branch overwrite: exit=%d stderr=%q", exit, stderr)
	}
	if status, got := fs.read(t, id, branch, "from-vm-branch.txt"); status != 200 || got != "vm-branch-write" {
		t.Fatalf("AgentFS branch read from-vm-branch.txt: status=%d body=%q", status, got)
	}
	if status, got := fs.read(t, id, branch, "marker.txt"); status != 200 || got != "vm-overwrite" {
		t.Fatalf("AgentFS branch read marker.txt: status=%d body=%q", status, got)
	}
	if status, got := fs.read(t, id, "main", "marker.txt"); status != 200 || got != "from-main" {
		t.Fatalf("AgentFS main marker.txt changed: status=%d body=%q", status, got)
	}
	exit, stdout, stderr = branchExec(t, mgr, c.ID, `cat /workspace/marker.txt`)
	if exit != 0 || stdout != "vm-overwrite" {
		t.Fatalf("guest read marker.txt after overwrite: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
	if status, _ := fs.read(t, id, "main", "from-vm-branch.txt"); status != 404 {
		t.Fatalf("main should not see from-vm-branch.txt, status=%d", status)
	}

	fs.putFile(t, id, branch, "from-api-branch.txt", "api-branch-content")
	exit, stdout, stderr = branchExec(t, mgr, c.ID, `cat /workspace/from-api-branch.txt`)
	if exit != 0 || strings.TrimSpace(stdout) != "api-branch-content" {
		t.Fatalf("guest read from-api-branch.txt: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}

	// .agent readonly protection inside the branch mount.
	status, stateBody := fs.state(t, id, branch)
	if status != 200 || !strings.Contains(stateBody, "branch-ready") {
		t.Fatalf("AgentFS branch state: status=%d body=%q", status, stateBody)
	}
	exit, stdout, stderr = branchExec(t, mgr, c.ID, `cat /workspace/.agent/state.json`)
	if exit != 0 || !strings.Contains(stdout, "branch-ready") {
		t.Fatalf("guest read branch state: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
	exit, _, stderr = branchExec(t, mgr, c.ID, `echo hack > /workspace/.agent/state.json`)
	if exit == 0 || !strings.Contains(stderr, "Read-only file system") {
		t.Fatalf("guest write to branch .agent/state.json should fail EROFS: exit=%d stderr=%q", exit, stderr)
	}
	if status, stateBody := fs.state(t, id, branch); status != 200 || !strings.Contains(stateBody, "branch-ready") {
		t.Fatalf("branch state changed after failed guest write: status=%d body=%q", status, stateBody)
	}
	if status, stateBody := fs.state(t, id, "main"); status != 200 || !strings.Contains(stateBody, "main-ready") {
		t.Fatalf("main state changed after failed guest write: status=%d body=%q", status, stateBody)
	}
	exit, _, stderr = branchExec(t, mgr, c.ID, `touch /workspace/ok.txt`)
	if exit != 0 {
		t.Fatalf("guest touch normal branch file: exit=%d stderr=%q", exit, stderr)
	}

	// API state write on the branch is immediately visible in the guest.
	fs.putState(t, id, branch, `{"phase":"branch-via-api"}`)
	exit, stdout, stderr = branchExec(t, mgr, c.ID, `cat /workspace/.agent/state.json`)
	if exit != 0 || !strings.Contains(stdout, "branch-via-api") {
		t.Fatalf("guest read API-written branch state: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}

	// Branch root itself rejects metadata mutation (AgentFS branch-root inode).
	exit, _, _ = branchExec(t, mgr, c.ID, `chmod 755 /workspace`)
	if exit == 0 {
		t.Fatal("chmod on branch root unexpectedly succeeded")
	}

	branchDestroyAll(t, mgr)
	entries, err := os.ReadDir(runDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("run dir not empty after cleanup: %v err=%v", entries, err)
	}
}

func TestRealVMBranchNotFoundAndHotPoolIsolation(t *testing.T) {
	fs := newBranchRealFS(t)
	mgr, _, runDir := newRealVMManager(t, map[string]int{"cpu.small": 3})
	id := fs.createWorkspace(t)
	defer branchDestroyAll(t, mgr)

	const branch = "feature/login"
	fs.putFile(t, id, "main", "marker.txt", "from-main")
	fs.createBranch(t, id, branch, "main")
	fs.putFile(t, id, branch, "marker.txt", "from-branch-login")

	if !mgr.WarmUp(60 * time.Second) {
		t.Fatal("warm up timed out")
	}
	mainCompute := branchAttach(t, mgr, id, "main")
	exit, stdout, stderr := branchExec(t, mgr, mainCompute.ID, `cat /workspace/marker.txt`)
	if exit != 0 || !strings.Contains(stdout, "from-main") {
		t.Fatalf("main guest marker: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
	if !mgr.WaitHot(id, "cpu.small", "main", 20*time.Second) {
		t.Fatalf("main hot view not ready: %+v", mgr.PoolStatus())
	}

	// Missing branch must be rejected before hot cache, without leaking a VM.
	missing := fmt.Sprintf("feature/does-not-exist-%d", time.Now().UnixNano())
	_, _, err := mgr.Attach(context.Background(), id, "cpu.small", missing)
	var ae *apierr.Error
	if !errors.As(err, &ae) || ae.Status != 404 || ae.Code != "branch_not_found" {
		t.Fatalf("missing branch attach err = %v, want 404 branch_not_found", err)
	}
	for _, info := range mgr.ListComputes() {
		if info.WorkspaceID == id && info.State == "attached" && info.Branch == missing {
			t.Fatalf("missing branch got an attached compute: %+v", info)
		}
	}
	// Warm-pool VMs legitimately occupy run dir; only the rejected attach must
	// not create an extra VM directory.
	entries, readErr := os.ReadDir(runDir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "warm_") {
			t.Fatalf("missing branch left unexpected run dir entry: %s", e.Name())
		}
	}

	// A branch attach must not receive main's hot view.
	resp, err := mgr.ExecRequest(context.Background(), id, branch, "cat /workspace/marker.txt", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 0 || !strings.Contains(resp.Stdout, "from-branch-login") || strings.Contains(resp.Stdout, "from-main") {
		t.Fatalf("branch ExecRequest stdout = %q stderr=%q exit=%d", resp.Stdout, resp.Stderr, resp.ExitCode)
	}
	if resp.Branch != branch {
		t.Fatalf("ExecRequest.Branch = %q, want %q", resp.Branch, branch)
	}
	branchCompute := branchAttach(t, mgr, id, branch)
	if branchCompute.Branch != branch || branchCompute.Info().Branch != branch {
		t.Fatalf("branch compute info = %+v", branchCompute.Info())
	}
	branchDestroyAll(t, mgr)
}
