package agent

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/app"
	"agent-sandbox/internal/httpapi"
	"agent-sandbox/internal/runtime"
)

const testPlan = "# Plan\n1. fix calc\n2. write result\n"

func newLocalAgentServer(t *testing.T) (*Client, *app.App, func()) {
	t.Helper()
	a, err := app.New(app.Options{
		DataDir: t.TempDir(),
		Runtime: runtime.NewLocalRuntime(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpapi.NewHandler(a))
	cleanup := func() {
		srv.Close()
		a.Close()
	}
	return New(srv.URL), a, cleanup
}

func seedAgentWorkspace(t *testing.T, c *Client, ws string) {
	t.Helper()
	if err := c.CreateWorkspace(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(context.Background(), ws, "plan.md", []byte(testPlan)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(context.Background(), ws, "calc.sh", []byte("#!/bin/sh\necho $(( $1 - $2 ))\n")); err != nil {
		t.Fatal(err)
	}
}

func TestDeterministicAgentLocal(t *testing.T) {
	c, _, cleanup := newLocalAgentServer(t)
	defer cleanup()
	const ws = "agent-det"
	seedAgentWorkspace(t, c, ws)

	res, err := RunDeterministic(context.Background(), c, ws)
	if err != nil {
		t.Fatal(err)
	}
	if res.ToolCalls != 4 {
		t.Fatalf("tool calls = %d, want 4", res.ToolCalls)
	}
	if !res.ConflictObserved {
		t.Fatal("expected a state conflict to be observed and resolved")
	}
	if res.FinalState.State["phase"] != "done" || res.FinalState.State["result"] != "result.txt" {
		t.Fatalf("final state = %+v", res.FinalState.State)
	}
	if res.FinalState.State["external"] != "writer-note" {
		t.Fatalf("external writer note lost: %+v", res.FinalState.State)
	}
	if res.Result != "7" {
		t.Fatalf("result = %q", res.Result)
	}
	data, err := c.ReadFile(context.Background(), ws, "result.txt")
	if err != nil || strings.TrimSpace(string(data)) != "7" {
		t.Fatalf("result.txt = %q err=%v", data, err)
	}
}

func realAgentVMEnabled() bool { return os.Getenv("SANDBOXD_TEST_VM") == "1" }

func newRealVMAgentServer(t *testing.T) (*Client, *app.App, func()) {
	t.Helper()
	if !realAgentVMEnabled() {
		t.Skip("set SANDBOXD_TEST_VM=1 on a KVM host to run real microVM agent test")
	}
	root := os.Getenv("SANDBOXD_ROOT")
	if root == "" {
		abs, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		root = abs
	}
	// Optional FS mode for real-machine integration (see SANDBOXD_TEST_FS_URL).
	fsURL := os.Getenv("SANDBOXD_TEST_FS_URL")
	mountRoot := os.Getenv("SANDBOXD_TEST_MOUNT_ROOT")
	if fsURL != "" && mountRoot == "" {
		mountRoot = "/run/agentfs"
	}
	a, err := app.New(app.Options{
		DataDir:     t.TempDir(),
		RuntimeName: "cloud-hypervisor",
		ProjectRoot: root,
		FSBaseURL:   fsURL,
		MountRoot:   mountRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpapi.NewHandler(a))
	runDir := filepath.Join(root, "run")
	cleanup := func() {
		srv.Close()
		a.Close()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			entries, err := os.ReadDir(runDir)
			if err == nil && len(entries) == 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if entries, _ := os.ReadDir(runDir); len(entries) != 0 {
			t.Errorf("run dir not empty after close: %v", entries)
		}
	}
	return New(srv.URL), a, cleanup
}

func TestDeterministicAgentRealVM(t *testing.T) {
	c, _, cleanup := newRealVMAgentServer(t)
	defer cleanup()
	// Unique per run so repeated FS-mode runs (SANDBOXD_TEST_FS_URL) do not
	// collide with a workspace left behind by an earlier run.
	ws := fmt.Sprintf("agent-det-vm-%d", time.Now().UnixNano())
	seedAgentWorkspace(t, c, ws)

	res, err := RunDeterministic(context.Background(), c, ws)
	if err != nil {
		t.Fatal(err)
	}
	if res.ToolCalls != 4 || !res.ConflictObserved {
		t.Fatalf("result = %+v", res)
	}
	if res.FinalState.State["phase"] != "done" || res.Result != "7" {
		t.Fatalf("final state = %+v result=%q", res.FinalState.State, res.Result)
	}
}
