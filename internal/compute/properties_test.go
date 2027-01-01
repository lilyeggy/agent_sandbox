package compute

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/proptest"
	"agent-sandbox/internal/runtime"
	"agent-sandbox/internal/workspace"
)

func TestPropertyMsBetweenIsNonNegative(t *testing.T) {
	type pair struct{ t0, t1 time.Time }
	proptest.Check(t, "ms-between", 500, func(r *rand.Rand) pair {
		base := time.Unix(1700000000, 0)
		t0 := base.Add(time.Duration(r.Int63n(int64(10 * time.Second))))
		delta := time.Duration(r.Int63n(int64(4*time.Second))) - 2*time.Second
		return pair{t0: t0, t1: t0.Add(delta)}
	}, func(in pair) error {
		got := msBetween(in.t0, in.t1)
		if got < 0 {
			return proptest.Errorf("negative latency %v for t0=%v t1=%v", got, in.t0, in.t1)
		}
		if in.t1.Before(in.t0) && got != 0 {
			return proptest.Errorf("clock skew not clamped: got %v", got)
		}
		want := round2(float64(in.t1.Sub(in.t0)) / float64(time.Millisecond))
		if want < 0 {
			want = 0
		}
		if got != want {
			return proptest.Errorf("got %v want %v", got, want)
		}
		return nil
	})
}

func TestPropertyNormalizeArgv(t *testing.T) {
	type argvCase struct {
		command string
		argv    []string
	}
	proptest.Check(t, "normalize-argv", 300, func(r *rand.Rand) argvCase {
		if r.Intn(2) == 0 {
			n := 1 + r.Intn(5)
			argv := make([]string, n)
			for i := range argv {
				argv[i] = strings.Repeat("a", r.Intn(5))
			}
			return argvCase{argv: argv}
		}
		cmds := []string{"", " ", "\t\n", "echo hi", "  cat plan.md  "}
		return argvCase{command: cmds[r.Intn(len(cmds))]}
	}, func(in argvCase) error {
		orig := append([]string(nil), in.argv...)
		got, err := normalizeArgv(in.command, in.argv)
		if len(in.argv) > 0 {
			if err != nil {
				return proptest.Errorf("argv rejected: %v", err)
			}
			if len(got) != len(orig) {
				return proptest.Errorf("len got %d want %d", len(got), len(orig))
			}
			for i := range got {
				if got[i] != orig[i] {
					return proptest.Errorf("argv[%d]=%q want %q", i, got[i], orig[i])
				}
			}
			if len(got) > 0 {
				got[0] = "mutated"
				if in.argv[0] != orig[0] {
					return proptest.Errorf("normalizeArgv aliased caller argv")
				}
			}
			return nil
		}
		if strings.TrimSpace(in.command) != "" {
			if err != nil {
				return proptest.Errorf("command rejected: %v", err)
			}
			want := []string{"/bin/bash", "-lc", in.command}
			if len(got) != len(want) {
				return proptest.Errorf("got %v want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					return proptest.Errorf("got %v want %v", got, want)
				}
			}
			return nil
		}
		var ae *apierr.Error
		if !errors.As(err, &ae) || ae.Status != 400 {
			return proptest.Errorf("empty command error = %v, want 400", err)
		}
		return nil
	})
}

func TestPropertyAttachComputeIDMatchesHandle(t *testing.T) {
	store, err := workspace.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, runtime.NewLocalRuntime(), &metrics.Metrics{}, map[string]int{"cpu.small": 3})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := store.Create("w"); err != nil {
		t.Fatal(err)
	}
	if !mgr.WarmUp(5 * time.Second) {
		t.Fatal("warm up timed out")
	}
	seen := map[string]bool{}
	proptest.Check(t, "compute-id-consistency", 20, func(r *rand.Rand) int { return r.Intn(2) }, func(_ int) error {
		c, _, err := mgr.Attach(context.Background(), "w", "cpu.small", "")
		if err != nil {
			return err
		}
		if c.Handle == nil {
			return proptest.Errorf("nil handle")
		}
		if c.ID != c.Handle.ComputeID() {
			return proptest.Errorf("Compute.ID=%q Handle.ComputeID()=%q", c.ID, c.Handle.ComputeID())
		}
		if seen[c.ID] {
			return proptest.Errorf("duplicate compute id %q", c.ID)
		}
		seen[c.ID] = true
		if _, err := mgr.Detach(c.ID, nil); err != nil {
			return err
		}
		return nil
	})
}
