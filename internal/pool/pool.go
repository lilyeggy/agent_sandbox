package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"agent-sandbox/internal/models"
	"agent-sandbox/internal/runtime"
)

type SlotStatus struct {
	Idle        int `json:"idle"`
	Target      int `json:"target"`
	Spawning    int `json:"spawning"`
	Hot         int `json:"hot,omitempty"`
	HotSpawning int `json:"hot_spawning,omitempty"`
}

type hotKey struct {
	spec        string
	workspaceID string
	branch      string
}

func normalizeBranch(branch string) string {
	if branch == "" {
		return "main"
	}
	return branch
}

func makeHotKey(spec, workspaceID, branch string) hotKey {
	return hotKey{spec: spec, workspaceID: workspaceID, branch: normalizeBranch(branch)}
}

// PathResolver maps a workspace ID and branch to the host directory that should
// be shared into a compute instance. The pool keys hot views by
// (spec, workspaceID, branch) and resolves the concrete source lazily at
// pre-attach time.
type PathResolver func(workspaceID, branch string) (string, error)

type hotEntry struct {
	handle    runtime.Handle
	breakdown map[string]float64
}

// WarmPool keeps pre-booted, workspace-agnostic microVMs ready per spec.
// It also keeps a small bounded cache of "hot" views: VMs that already have a
// specific workspace hotplugged and mounted. A hot hit skips virtiofsd start,
// device hotplug and guest mount, so attach becomes a map lookup.
type WarmPool struct {
	rt    runtime.Runtime
	sizes map[string]int

	mu       sync.Mutex
	cond     *sync.Cond
	idle     map[string][]runtime.Handle
	spawning map[string]int
	hot      map[hotKey][]hotEntry
	hotSpawn map[hotKey]int
	hotOrder []hotKey
	// hotGen is bumped when a key is evicted; in-flight spawns carry the
	// generation they were started with and drop their handle if it changed,
	// so an evicted key's late spawn can never publish a stale hot view.
	hotGen map[hotKey]uint64
	maxHot int
	closed bool
	wg     sync.WaitGroup

	// resolvePath resolves the host directory to share for a (workspaceID, branch)
	// at hot-view pre-attach time. nil means "pass an empty path" (fake runtimes
	// in unit tests ignore it).
	resolvePath PathResolver

	// retryDelay is the backoff after a failed StartIdle. It is a field so
	// property tests can set it to zero.
	retryDelay time.Duration
}

const defaultMaxHotWorkspaces = 8

func New(rt runtime.Runtime, sizes map[string]int) (*WarmPool, error) {
	p := &WarmPool{
		rt:         rt,
		sizes:      map[string]int{},
		idle:       map[string][]runtime.Handle{},
		spawning:   map[string]int{},
		hot:        map[hotKey][]hotEntry{},
		hotSpawn:   map[hotKey]int{},
		hotGen:     map[hotKey]uint64{},
		maxHot:     defaultMaxHotWorkspaces,
		retryDelay: 500 * time.Millisecond,
	}
	for name, count := range sizes {
		if count <= 0 {
			continue
		}
		spec, ok := models.Specs[name]
		if !ok {
			return nil, fmt.Errorf("unknown spec in warm pool: %s", name)
		}
		if spec.Kind != "cpu" {
			return nil, fmt.Errorf("warm pool only supports CPU specs, got %s", name)
		}
		p.sizes[name] = count
		p.idle[name] = nil
		p.spawning[name] = 0
	}
	p.cond = sync.NewCond(&p.mu)
	if len(p.sizes) > 0 {
		go p.loop()
	}
	return p, nil
}

func (p *WarmPool) loop() {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		launched := false
		for name, target := range p.sizes {
			for len(p.idle[name])+p.spawning[name] < target {
				p.spawning[name]++
				p.wg.Add(1)
				go p.spawnOne(name)
				launched = true
			}
		}
		if launched {
			p.mu.Unlock()
			continue
		}
		p.cond.Wait()
		p.mu.Unlock()
	}
}

func (p *WarmPool) spawnOne(specName string) {
	defer p.wg.Done()
	computeID := "warm_" + randHex(4)
	handle, err := p.rt.StartIdle(context.Background(), computeID, models.Specs[specName])
	if err != nil {
		if p.retryDelay > 0 {
			time.Sleep(p.retryDelay)
		}
	}
	p.mu.Lock()
	p.spawning[specName]--
	var extra runtime.Handle
	if handle != nil {
		if p.closed || len(p.idle[specName]) >= p.sizes[specName] {
			extra = handle
		} else {
			p.idle[specName] = append(p.idle[specName], handle)
		}
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	if extra != nil {
		_ = extra.Destroy()
	}
}

func (p *WarmPool) Acquire(specName string) (runtime.Handle, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, false
	}
	list := p.idle[specName]
	if len(list) == 0 {
		return nil, false
	}
	h := list[len(list)-1]
	p.idle[specName] = list[:len(list)-1]
	p.cond.Broadcast()
	return h, true
}

// SetPathResolver installs the host-directory resolver used when pre-attaching
// hot views. It must be called before EnsureHot is used.
func (p *WarmPool) SetPathResolver(fn PathResolver) {
	p.mu.Lock()
	p.resolvePath = fn
	p.mu.Unlock()
}

// EnsureHot asynchronously prepares one pre-attached VM for (spec, workspace, branch).
// It only uses a spare generic warm VM (keeping at least one idle for immediate
// demand) and requires a pool target of at least 3; otherwise it is a no-op.
func (p *WarmPool) EnsureHot(specName, workspaceID, branch string) {
	if workspaceID == "" {
		return
	}
	key := makeHotKey(specName, workspaceID, branch)
	var evicted []runtime.Handle
	p.mu.Lock()
	if p.closed || p.maxHot <= 0 || p.sizes[specName] < 3 {
		p.mu.Unlock()
		return
	}
	if _, ok := p.hot[key]; !ok {
		for len(p.hot) >= p.maxHot && len(p.hotOrder) > 0 {
			old := p.hotOrder[0]
			p.hotOrder = p.hotOrder[1:]
			for _, e := range p.hot[old] {
				evicted = append(evicted, e.handle)
			}
			delete(p.hot, old)
			// Invalidate any in-flight spawn for the evicted key so it cannot
			// publish a stale view if the key is re-added before it finishes.
			p.hotGen[old]++
		}
		p.hot[key] = nil
		p.hotOrder = append(p.hotOrder, key)
	}
	if len(p.hot[key])+p.hotSpawn[key] >= 1 {
		p.mu.Unlock()
		for _, h := range evicted {
			_ = h.Destroy()
		}
		return
	}
	gen := p.hotGen[key]
	p.hotSpawn[key]++
	p.wg.Add(1)
	p.mu.Unlock()
	for _, h := range evicted {
		_ = h.Destroy()
	}
	go p.spawnHot(key, gen)
}

func (p *WarmPool) spawnHot(key hotKey, gen uint64) {
	defer p.wg.Done()
	var handle runtime.Handle
	p.mu.Lock()
	if !p.closed && len(p.idle[key.spec]) > 1 {
		list := p.idle[key.spec]
		handle = list[len(list)-1]
		p.idle[key.spec] = list[:len(list)-1]
		p.cond.Broadcast()
	}
	resolve := p.resolvePath
	p.mu.Unlock()
	if handle == nil {
		p.finishHotSpawn(key, gen, nil, nil)
		return
	}
	workspacePath := ""
	if resolve != nil {
		path, err := resolve(key.workspaceID, key.branch)
		if err != nil {
			_ = handle.Destroy()
			p.finishHotSpawn(key, gen, nil, nil)
			return
		}
		workspacePath = path
	}
	breakdown, err := p.rt.AttachWorkspace(context.Background(), handle, key.workspaceID, workspacePath)
	if err != nil {
		_ = handle.Destroy()
		p.finishHotSpawn(key, gen, nil, nil)
		return
	}
	p.finishHotSpawn(key, gen, handle, breakdown)
}

func (p *WarmPool) finishHotSpawn(key hotKey, gen uint64, handle runtime.Handle, breakdown map[string]float64) {
	p.mu.Lock()
	if n := p.hotSpawn[key] - 1; n <= 0 {
		delete(p.hotSpawn, key)
	} else {
		p.hotSpawn[key] = n
	}
	var extra runtime.Handle
	if handle != nil {
		if p.closed || p.hotGen[key] != gen {
			extra = handle
		} else if _, ok := p.hot[key]; !ok {
			extra = handle
		} else if len(p.hot[key]) >= 1 {
			extra = handle
		} else {
			p.hot[key] = append(p.hot[key], hotEntry{handle: handle, breakdown: copyTimings(breakdown)})
		}
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	if extra != nil {
		_ = extra.Destroy()
	}
}

// EvictWorkspace removes and destroys all cached hot views for workspaceID,
// leaving other workspaces' entries untouched. In-flight spawns for evicted
// keys are invalidated via hotGen and destroy their handles on completion.
func (p *WarmPool) EvictWorkspace(workspaceID string) {
	if workspaceID == "" {
		return
	}
	var evicted []runtime.Handle
	p.mu.Lock()
	if !p.closed {
		removed := false
		for key, list := range p.hot {
			if key.workspaceID != workspaceID {
				continue
			}
			removed = true
			p.hotGen[key]++
			for _, e := range list {
				evicted = append(evicted, e.handle)
			}
			delete(p.hot, key)
		}
		if removed {
			order := p.hotOrder[:0]
			for _, k := range p.hotOrder {
				if k.workspaceID != workspaceID {
					order = append(order, k)
				}
			}
			p.hotOrder = order
			p.cond.Broadcast()
		}
	}
	p.mu.Unlock()
	for _, h := range evicted {
		_ = h.Destroy()
	}
}

func copyTimings(in map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (p *WarmPool) AcquireHot(specName, workspaceID, branch string) (runtime.Handle, map[string]float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, false
	}
	key := makeHotKey(specName, workspaceID, branch)
	list := p.hot[key]
	if len(list) == 0 {
		return nil, nil, false
	}
	e := list[len(list)-1]
	p.hot[key] = list[:len(list)-1]
	p.cond.Broadcast()
	return e.handle, copyTimings(e.breakdown), true
}

func (p *WarmPool) WaitHot(specName, workspaceID, branch string, timeout time.Duration) bool {
	key := makeHotKey(specName, workspaceID, branch)
	deadline := time.Now().Add(timeout)
	for {
		p.mu.Lock()
		ready := !p.closed && len(p.hot[key]) > 0
		closed := p.closed
		p.mu.Unlock()
		if ready {
			return true
		}
		if closed || time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (p *WarmPool) Status() map[string]SlotStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	hotIdle := map[string]int{}
	hotSpawning := map[string]int{}
	for key, list := range p.hot {
		hotIdle[key.spec] += len(list)
	}
	for key, n := range p.hotSpawn {
		hotSpawning[key.spec] += n
	}
	out := map[string]SlotStatus{}
	for name, target := range p.sizes {
		out[name] = SlotStatus{
			Idle:        len(p.idle[name]),
			Target:      target,
			Spawning:    p.spawning[name],
			Hot:         hotIdle[name],
			HotSpawning: hotSpawning[name],
		}
	}
	return out
}

func (p *WarmPool) WaitReady(timeout time.Duration) bool {
	if len(p.sizes) == 0 {
		return true
	}
	deadline := time.Now().Add(timeout)
	for {
		p.mu.Lock()
		ready := !p.closed
		if ready {
			for name, target := range p.sizes {
				if len(p.idle[name]) < target || p.spawning[name] != 0 {
					ready = false
					break
				}
			}
		}
		closed := p.closed
		p.mu.Unlock()
		if ready {
			return true
		}
		if closed || time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *WarmPool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	var handles []runtime.Handle
	for name := range p.idle {
		handles = append(handles, p.idle[name]...)
		p.idle[name] = nil
	}
	for _, list := range p.hot {
		for _, e := range list {
			handles = append(handles, e.handle)
		}
	}
	p.hot = map[hotKey][]hotEntry{}
	p.hotOrder = nil
	p.cond.Broadcast()
	p.mu.Unlock()
	for _, h := range handles {
		_ = h.Destroy()
	}
	p.wg.Wait()
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
