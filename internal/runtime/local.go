package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"agent-sandbox/internal/models"
)

// LocalRuntime is a fake, non-sandboxed runtime for unit tests and local demos.
// It runs commands as ordinary host processes with cwd set to the workspace.
type LocalRuntime struct{}

func NewLocalRuntime() *LocalRuntime { return &LocalRuntime{} }

func (*LocalRuntime) Name() string { return "local" }

type localHandle struct {
	computeID     string
	mu            sync.Mutex
	workspacePath string
	lastAttach    map[string]float64
}

func (h *localHandle) ComputeID() string { return h.computeID }
func (h *localHandle) PID() int          { return os.Getpid() }
func (h *localHandle) LastAttachTimings() map[string]float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]float64{}
	for k, v := range h.lastAttach {
		out[k] = v
	}
	return out
}

func (h *localHandle) Exec(ctx context.Context, execID string, argv []string, opts ExecOptions) (ExecResult, error) {
	h.mu.Lock()
	dir := h.workspacePath
	h.mu.Unlock()
	if dir == "" {
		dir = "/tmp"
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if opts.Timeout != nil {
		runCtx, cancel = context.WithTimeout(ctx, *opts.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = dir
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	started := time.Now()
	err := cmd.Run()
	ended := time.Now()
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 127
			if errBuf.Len() == 0 {
				errBuf.WriteString(err.Error())
			}
		}
	}
	res := ExecResult{
		Stdout:    outBuf.String(),
		Stderr:    errBuf.String(),
		ExitCode:  exitCode,
		TimedOut:  timedOut,
		StartedAt: started,
		EndedAt:   ended,
	}
	if outBuf.Len() > 0 || errBuf.Len() > 0 {
		res.FirstOutputAt = ended
	}
	return res, nil
}

func (h *localHandle) Destroy() error { return nil }

func (*LocalRuntime) StartIdle(ctx context.Context, computeID string, spec models.Spec) (Handle, error) {
	if spec.Kind != "cpu" {
		return nil, fmt.Errorf("spec %q is not supported by LocalRuntime", spec.Name)
	}
	return &localHandle{computeID: computeID}, nil
}

func (*LocalRuntime) AttachWorkspace(ctx context.Context, h Handle, workspaceID, workspacePath string) (map[string]float64, error) {
	lh, ok := h.(*localHandle)
	if !ok {
		return nil, fmt.Errorf("unexpected handle type %T", h)
	}
	t0 := time.Now()
	lh.mu.Lock()
	if lh.workspacePath != "" {
		lh.mu.Unlock()
		return nil, fmt.Errorf("workspace already attached")
	}
	lh.workspacePath = workspacePath
	lh.lastAttach = map[string]float64{"bind_ms": round2(float64(time.Since(t0)) / float64(time.Millisecond))}
	timings := map[string]float64{}
	for k, v := range lh.lastAttach {
		timings[k] = v
	}
	lh.mu.Unlock()
	return timings, nil
}

func (r *LocalRuntime) Start(ctx context.Context, computeID string, spec models.Spec, workspaceID, workspacePath string) (Handle, error) {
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

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
