package pool

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-sandbox/internal/models"
	"agent-sandbox/internal/proptest"
	"agent-sandbox/internal/runtime"
)

type fakeHandle struct {
	id         string
	live       *atomic.Int32
	destroyed  atomic.Int32
	mu         sync.Mutex
	attached   bool
	attachedWS string
}

func (h *fakeHandle) ComputeID() string { return h.id }
func (h *fakeHandle) PID() int          { return 1 }
func (h *fakeHandle) LastAttachTimings() map[string]float64 {
	return map[string]float64{}
}
func (h *fakeHandle) Exec(context.Context, string, []string, runtime.ExecOptions) (runtime.ExecResult, error) {
	return runtime.ExecResult{}, nil
}
func (h *fakeHandle) Destroy() error {
	if h.destroyed.CompareAndSwap(0, 1) {
		h.live.Add(-1)
	}
	return nil
}

type fakeRuntime struct {
	delay       time.Duration
	attachDelay time.Duration
	failFirst   atomic.Int32
	created     atomic.Int32
	live        atomic.Int32
}

func (f *fakeRuntime) Name() string { return "fake" }
func (f *fakeRuntime) StartIdle(ctx context.Context, computeID string, spec models.Spec) (runtime.Handle, error) {
	if f.failFirst.Add(-1) >= 0 {
		return nil, fmt.Errorf("injected start failure")
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	n := f.created.Add(1)
	f.live.Add(1)
	return &fakeHandle{id: fmt.Sprintf("%s-%d", computeID, n), live: &f.live}, nil
}
func (f *fakeRuntime) AttachWorkspace(ctx context.Context, h runtime.Handle, workspaceID, workspacePath string) (map[string]float64, error) {
	fh, ok := h.(*fakeHandle)
	if !ok {
		return nil, fmt.Errorf("bad handle")
	}
	if f.attachDelay > 0 {
		select {
		case <-time.After(f.attachDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.attached {
		return nil, fmt.Errorf("already attached")
	}
	fh.attached = true
	fh.attachedWS = workspaceID
	return map[string]float64{"fake_ms": 0.1}, nil
}
func (f *fakeRuntime) Start(ctx context.Context, computeID string, spec models.Spec, workspaceID, workspacePath string) (runtime.Handle, error) {
	h, err := f.StartIdle(ctx, computeID, spec)
	if err != nil {
		return nil, err
	}
	if _, err := f.AttachWorkspace(ctx, h, workspaceID, workspacePath); err != nil {
		_ = h.Destroy()
		return nil, err
	}
	return h, nil
}

func checkSlotInvariants(t *testing.T, p *WarmPool) {
	t.Helper()
	for name, st := range p.Status() {
		if st.Idle < 0 || st.Spawning < 0 {
			t.Fatalf("%s: negative counts: %+v", name, st)
		}
		if st.Idle > st.Target {
			t.Fatalf("%s: idle %d > target %d", name, st.Idle, st.Target)
		}
		if st.Idle+st.Spawning > st.Target {
			t.Fatalf("%s: idle+spawning %d > target %d (%+v)", name, st.Idle+st.Spawning, st.Target, st)
		}
	}
}

type poolCase struct {
	target int
	delay  int
}

func TestPropertyWarmPoolSlotInvariantsReal(t *testing.T) {
	proptest.Check(t, "pool-slots", 8, func(r *rand.Rand) poolCase {
		return poolCase{target: 1 + r.Intn(4), delay: r.Intn(20)}
	}, func(in poolCase) error {
		rt := &fakeRuntime{delay: time.Duration(in.delay) * 100 * time.Microsecond}
		p, err := New(rt, map[string]int{"cpu.small": in.target})
		if err != nil {
			return err
		}
		p.retryDelay = 0
		if !p.WaitReady(5 * time.Second) {
			p.Close()
			return proptest.Errorf("warm up timeout: %+v", p.Status())
		}
		checkSlotInvariants(t, p)
		var held []runtime.Handle
		seen := map[string]bool{}
		r := rand.New(rand.NewSource(int64(in.target*100 + in.delay)))
		for step := 0; step < 12; step++ {
			switch r.Intn(3) {
			case 0:
				if h, ok := p.Acquire("cpu.small"); ok {
					if seen[h.ComputeID()] {
						return proptest.Errorf("duplicate handle acquired: %s", h.ComputeID())
					}
					seen[h.ComputeID()] = true
					held = append(held, h)
				}
			case 1:
				if !p.WaitReady(5 * time.Second) {
					return proptest.Errorf("wait ready timeout: %+v", p.Status())
				}
			default:
				checkSlotInvariants(t, p)
			}
		}
		p.Close()
		for _, h := range held {
			_ = h.Destroy()
		}
		if live := rt.live.Load(); live != 0 {
			return proptest.Errorf("live handles after close = %d", live)
		}
		return nil
	})
}

func TestWarmPoolSpawnErrorRetriesWithoutLeak(t *testing.T) {
	rt := &fakeRuntime{}
	rt.failFirst.Store(1)
	p, err := New(rt, map[string]int{"cpu.small": 1})
	if err != nil {
		t.Fatal(err)
	}
	p.retryDelay = 0
	if !p.WaitReady(5 * time.Second) {
		t.Fatalf("warm up timeout: %+v", p.Status())
	}
	checkSlotInvariants(t, p)
	if st := p.Status()["cpu.small"]; st.Idle != 1 || st.Spawning != 0 {
		t.Fatalf("status = %+v", st)
	}
	p.Close()
	if live := rt.live.Load(); live != 0 {
		t.Fatalf("live handles after close = %d", live)
	}
}

func TestPropertyHotPoolBoundedAndDestroyed(t *testing.T) {
	proptest.Check(t, "hot-pool", 6, func(r *rand.Rand) int { return 2 + r.Intn(4) }, func(nWorkspaces int) error {
		rt := &fakeRuntime{delay: 100 * time.Microsecond}
		p, err := New(rt, map[string]int{"cpu.small": 3})
		if err != nil {
			return err
		}
		p.SetPathResolver(func(id string) (string, error) { return "/workspaces/" + id, nil })
		p.retryDelay = 0
		p.maxHot = 2
		if !p.WaitReady(5 * time.Second) {
			p.Close()
			return proptest.Errorf("warm up timeout")
		}
		var acquired []runtime.Handle
		for i := 0; i < nWorkspaces; i++ {
			ws := fmt.Sprintf("ws%d", i)
			key := hotKey{spec: "cpu.small", workspaceID: ws}
			p.EnsureHot("cpu.small", ws)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				p.mu.Lock()
				_, exists := p.hot[key]
				nReady := len(p.hot[key])
				nSpawn := p.hotSpawn[key]
				p.mu.Unlock()
				if nReady > 0 || !exists || nSpawn == 0 {
					break
				}
				time.Sleep(time.Millisecond)
			}
			p.mu.Lock()
			nHot := len(p.hot)
			for key, list := range p.hot {
				if len(list) > 1 {
					p.mu.Unlock()
					return proptest.Errorf("hot key %+v has %d entries", key, len(list))
				}
			}
			p.mu.Unlock()
			if nHot > p.maxHot {
				return proptest.Errorf("hot keys %d > max %d", nHot, p.maxHot)
			}
			if h, _, ok := p.AcquireHot("cpu.small", ws); ok {
				acquired = append(acquired, h)
			}
		}
		p.Close()
		for _, h := range acquired {
			_ = h.Destroy()
		}
		if live := rt.live.Load(); live != 0 {
			return proptest.Errorf("live handles after close = %d", live)
		}
		return nil
	})
}
