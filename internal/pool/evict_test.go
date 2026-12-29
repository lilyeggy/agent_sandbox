package pool

import (
	"testing"
	"time"

	"agent-sandbox/internal/runtime"
)

func waitHotKey(t *testing.T, p *WarmPool, key hotKey) {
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

func TestEvictWorkspaceRemovesOnlyTargetHotEntries(t *testing.T) {
	rt := &fakeRuntime{}
	p, err := New(rt, map[string]int{"cpu.small": 3})
	if err != nil {
		t.Fatal(err)
	}
	p.retryDelay = 0
	p.SetPathResolver(func(id string) (string, error) { return "/workspaces/" + id, nil })
	if !p.WaitReady(5 * time.Second) {
		t.Fatalf("warm up timeout: %+v", p.Status())
	}
	key1 := hotKey{spec: "cpu.small", workspaceID: "w1"}
	key2 := hotKey{spec: "cpu.small", workspaceID: "w2"}
	p.EnsureHot("cpu.small", "w1")
	p.EnsureHot("cpu.small", "w2")
	waitHotKey(t, p, key1)
	waitHotKey(t, p, key2)

	p.mu.Lock()
	h1, ok1 := p.hot[key1][0].handle.(*fakeHandle)
	h2, ok2 := p.hot[key2][0].handle.(*fakeHandle)
	p.mu.Unlock()
	if !ok1 || !ok2 {
		t.Fatal("unexpected handle type")
	}
	if h1.destroyed.Load() != 0 || h2.destroyed.Load() != 0 {
		t.Fatal("fresh hot handles must not be destroyed")
	}

	p.EvictWorkspace("w1")

	p.mu.Lock()
	_, still1 := p.hot[key1]
	list2 := len(p.hot[key2])
	p.mu.Unlock()
	if still1 {
		t.Fatal("w1 hot entry should be evicted")
	}
	if h1.destroyed.Load() != 1 {
		t.Fatalf("w1 handle destroyed=%d want 1", h1.destroyed.Load())
	}
	if list2 != 1 {
		t.Fatalf("w2 hot entries=%d want 1", list2)
	}
	if h2.destroyed.Load() != 0 {
		t.Fatal("w2 handle must not be destroyed by evicting w1")
	}
	if _, _, ok := p.AcquireHot("cpu.small", "w1"); ok {
		t.Fatal("AcquireHot(w1) should miss after eviction")
	}
	h, _, ok := p.AcquireHot("cpu.small", "w2")
	if !ok || h.(*fakeHandle) != h2 {
		t.Fatal("AcquireHot(w2) should return the preserved handle")
	}
	_ = h.Destroy()
	p.Close()
	if live := rt.live.Load(); live != 0 {
		t.Fatalf("live handles after close = %d", live)
	}
}

func TestEvictWorkspaceInvalidatesInFlightSpawn(t *testing.T) {
	rt := &fakeRuntime{attachDelay: 80 * time.Millisecond}
	p, err := New(rt, map[string]int{"cpu.small": 3})
	if err != nil {
		t.Fatal(err)
	}
	p.retryDelay = 0
	p.SetPathResolver(func(id string) (string, error) { return "/workspaces/" + id, nil })
	if !p.WaitReady(5 * time.Second) {
		t.Fatalf("warm up timeout: %+v", p.Status())
	}
	key := hotKey{spec: "cpu.small", workspaceID: "w1"}
	p.EnsureHot("cpu.small", "w1")
	// Wait until the hot spawn is in flight (handle popped from idle, attach slow).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		n := p.hotSpawn[key]
		p.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	p.EvictWorkspace("w1")

	// Wait for the in-flight spawn to complete and be discarded.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		_, inMap := p.hot[key]
		spawn := p.hotSpawn[key]
		p.mu.Unlock()
		if spawn == 0 {
			if inMap {
				t.Fatal("evicted in-flight spawn must not publish a hot entry")
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	p.mu.Lock()
	_, inMap := p.hot[key]
	p.mu.Unlock()
	if inMap {
		t.Fatal("evicted in-flight spawn must not publish a hot entry")
	}
	// The discarded handle must be destroyed; the pool refills back to target 3.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && rt.live.Load() != 3 {
		time.Sleep(time.Millisecond)
	}
	if live := rt.live.Load(); live != 3 {
		t.Fatalf("live handles = %d want 3 (discarded handle must be destroyed)", live)
	}
	p.Close()
	if live := rt.live.Load(); live != 0 {
		t.Fatalf("live handles after close = %d", live)
	}
}

func TestEvictWorkspaceUnknownOrEmptyIsNoop(t *testing.T) {
	rt := &fakeRuntime{}
	p, err := New(rt, map[string]int{"cpu.small": 3})
	if err != nil {
		t.Fatal(err)
	}
	p.retryDelay = 0
	p.SetPathResolver(func(id string) (string, error) { return "/workspaces/" + id, nil })
	if !p.WaitReady(5 * time.Second) {
		t.Fatalf("warm up timeout: %+v", p.Status())
	}
	key := hotKey{spec: "cpu.small", workspaceID: "w1"}
	p.EnsureHot("cpu.small", "w1")
	waitHotKey(t, p, key)
	p.EvictWorkspace("")
	p.EvictWorkspace("does-not-exist")
	p.mu.Lock()
	n := len(p.hot[key])
	p.mu.Unlock()
	if n != 1 {
		t.Fatalf("unrelated evict removed w1 entry: n=%d", n)
	}
	p.Close()
	var _ runtime.Handle
}
