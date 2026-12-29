package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/workspace"
)

func findWsctl(t *testing.T, root string) string {
	t.Helper()
	if p := os.Getenv("SANDBOXD_WSCTL"); p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return abs
			}
		}
	}
	candidates := []string{filepath.Join(root, "bin", "wsctl"), filepath.Join(root, "wsctl")}
	if p, err := exec.LookPath("wsctl"); err == nil {
		candidates = append(candidates, p)
	}
	for _, p := range candidates {
		if abs, err := filepath.Abs(p); err == nil {
			if st, err := os.Stat(abs); err == nil && !st.IsDir() {
				return abs
			}
		}
	}
	out := filepath.Join(t.TempDir(), "wsctl")
	goBin := os.Getenv("GO")
	if goBin == "" {
		goBin = "go"
	}
	cmd := exec.Command(goBin, "build", "-o", out, "./cmd/wsctl")
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build wsctl: %v\n%s", err, b)
	}
	return out
}

func realAgentEnabled() bool { return os.Getenv("SANDBOXD_TEST_REAL_AGENT") == "1" }

// On Windows, exec.LookPath("claude") resolves to the npm .cmd shim, which
// mangles multi-line arguments and drops flags after them. Point at the real
// executable next to the shim instead.
func resolveRealAgentBin(bin string) string {
	if runtime.GOOS != "windows" || bin == "" {
		return bin
	}
	p, err := exec.LookPath(bin)
	if err != nil || !strings.EqualFold(filepath.Ext(p), ".cmd") || !strings.Contains(strings.ToLower(filepath.Base(p)), "claude") {
		return bin
	}
	exe := filepath.Join(filepath.Dir(p), "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	if st, err := os.Stat(exe); err == nil && !st.IsDir() {
		return exe
	}
	return bin
}

func projectRootForTest(t *testing.T) string {
	t.Helper()
	if r := os.Getenv("SANDBOXD_ROOT"); r != "" {
		abs, err := filepath.Abs(r)
		if err != nil {
			t.Fatal(err)
		}
		return abs
	}
	abs, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

const realAgentPrompt = `You are a coding agent. You have a CLI tool "wsctl" for the sandbox workspace API.
SANDBOXD_URL and SANDBOXD_WORKSPACE=agent-real are set in your environment.
Use ONLY wsctl to access the workspace; do NOT create or edit files in the current working directory.
Do these steps:
1. Run: wsctl state get agent-real
2. Run: wsctl tree agent-real
3. Run: wsctl read agent-real plan.md
4. Run a sandbox command: wsctl exec agent-real "echo compute-ok > compute-proof.txt"
5. Write result.txt with exact content agent-real-ok using: echo agent-real-ok | wsctl write agent-real result.txt
6. Update agent state with: wsctl state patch agent-real '{"phase":"done","result":"result.txt"}'
7. Reply with one short line confirming the task is complete.
`

func TestRealAgentIntegration(t *testing.T) {
	if !realAgentEnabled() {
		t.Skip("set SANDBOXD_TEST_REAL_AGENT=1 to run a real LLM agent integration test")
	}
	root := projectRootForTest(t)
	wsctl := findWsctl(t, root)

	var (
		c       *Client
		cleanup func()
	)
	if ext := os.Getenv("SANDBOXD_EXTERNAL_URL"); ext != "" {
		c = New(ext)
		cleanup = func() {}
	} else if realAgentVMEnabled() {
		c, _, cleanup = newRealVMAgentServer(t)
	} else {
		c, _, cleanup = newLocalAgentServer(t)
	}
	defer cleanup()

	ctx := context.Background()
	const ws = "agent-real"
	seedAgentWorkspace(t, c, ws)
	if _, err := c.PutState(ctx, ws, map[string]any{
		"agent": "real",
		"goal":  "use wsctl to complete the task",
		"phase": "started",
	}, "", "*"); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	pathEnv := filepath.Dir(wsctl) + string(os.PathListSeparator) + os.Getenv("PATH")
	env := append(os.Environ(),
		"SANDBOXD_URL="+c.BaseURL,
		"SANDBOXD_WORKSPACE="+ws,
		"SANDBOXD_PROMPT="+realAgentPrompt,
		"PATH="+pathEnv,
	)

	runCtx, cancel := context.WithTimeout(ctx, 240*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if raw := os.Getenv("SANDBOXD_REAL_AGENT_CMD"); raw != "" {
		cmd = exec.CommandContext(runCtx, "sh", "-c", raw)
	} else {
		bin := resolveRealAgentBin(os.Getenv("SANDBOXD_REAL_AGENT_BIN"))
		if bin == "" {
			bin = "opencode"
		}
		model := os.Getenv("SANDBOXD_REAL_AGENT_MODEL")
		if strings.Contains(strings.ToLower(filepath.Base(bin)), "claude") {
			args := []string{"-p", realAgentPrompt, "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--allowedTools", "Bash(*)", "--output-format", "text"}
			if model != "" {
				args = append(args, "--model", model)
			}
			cmd = exec.CommandContext(runCtx, bin, args...)
		} else {
			args := []string{"run", "--auto"}
			if model != "" {
				args = append(args, "-m", model)
			}
			args = append(args, realAgentPrompt)
			cmd = exec.CommandContext(runCtx, bin, args...)
		}
	}
	cmd.Dir = workDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("real agent timed out after 240s; output:\n%s", tailString(string(out), 4000))
		}
		t.Fatalf("real agent failed: %v\noutput:\n%s", err, tailString(string(out), 4000))
	}

	// The real agent must have completed the task through the workspace API,
	// including a real sandbox compute exec.
	result, err := c.ReadFile(ctx, ws, "result.txt")
	if err != nil || strings.TrimSpace(string(result)) != "agent-real-ok" {
		t.Fatalf("result.txt = %q err=%v\nagent output:\n%s", result, err, tailString(string(out), 4000))
	}
	proof, err := c.ReadFile(ctx, ws, "compute-proof.txt")
	if err != nil || strings.TrimSpace(string(proof)) != "compute-ok" {
		t.Fatalf("compute-proof.txt = %q err=%v\nagent output:\n%s", proof, err, tailString(string(out), 4000))
	}
	st, err := c.GetState(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if st.State["phase"] != "done" || st.State["result"] != "result.txt" {
		t.Fatalf("agent state = %+v\nagent output:\n%s", st.State, tailString(string(out), 4000))
	}
	if err := noAttachedCompute(ctx, c); err != nil {
		t.Fatalf("after real agent: %v", err)
	}
	tree, err := c.Tree(ctx, ws, "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, e := range tree {
		paths[e.Path] = true
	}
	for _, want := range []string{workspace.StatePath, "result.txt", "compute-proof.txt"} {
		if !paths[want] {
			t.Fatalf("workspace tree missing %s: %+v", want, tree)
		}
	}
}

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
