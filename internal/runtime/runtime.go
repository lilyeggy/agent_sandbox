package runtime

import (
	"context"
	"time"

	"agent-sandbox/internal/models"
)

type ExecOptions struct {
	Cwd            string
	Env            map[string]string
	Timeout        *time.Duration
	MaxOutputBytes *int
}

type ExecResult struct {
	Stdout        string
	Stderr        string
	ExitCode      int
	TimedOut      bool
	Truncated     bool
	StartedAt     time.Time
	FirstOutputAt time.Time // zero if the command produced no output
	EndedAt       time.Time
}

// Handle is one idle or attached compute instance.
type Handle interface {
	ComputeID() string
	PID() int
	Exec(ctx context.Context, execID string, argv []string, opts ExecOptions) (ExecResult, error)
	Destroy() error
	LastAttachTimings() map[string]float64
}

// Runtime starts compute instances and attaches live workspace views to them.
type Runtime interface {
	Name() string
	StartIdle(ctx context.Context, computeID string, spec models.Spec) (Handle, error)
	AttachWorkspace(ctx context.Context, h Handle, workspaceID, workspacePath string) (map[string]float64, error)
	Start(ctx context.Context, computeID string, spec models.Spec, workspaceID, workspacePath string) (Handle, error)
}
