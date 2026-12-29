package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-sandbox/internal/app"
	"agent-sandbox/internal/httpapi"
)

type latency struct {
	AttachMs      float64  `json:"attach_ms"`
	FirstOutputMs *float64 `json:"first_output_ms"`
	ExecMs        float64  `json:"exec_ms"`
	HandoffMs     *float64 `json:"handoff_ms"`
	WallMs        float64  `json:"wall_ms"`
}

type execResp struct {
	Stdout          string             `json:"stdout"`
	Stderr          string             `json:"stderr"`
	ExitCode        int                `json:"exit_code"`
	TimedOut        bool               `json:"timed_out"`
	Truncated       bool               `json:"truncated"`
	ComputeID       string             `json:"compute_id"`
	Attached        bool               `json:"attached"`
	WarmHit         bool               `json:"warm_hit"`
	AttachBreakdown map[string]float64 `json:"attach_breakdown"`
	Latency         latency            `json:"latency"`
}

type row struct {
	WarmHit   bool
	ExitCode  int
	AttachMs  float64
	FirstOut  *float64
	ExecMs    float64
	HandoffMs *float64
	WallMs    float64
	Breakdown map[string]float64
}

type harness struct {
	a         *app.App
	srv       *http.Server
	base      string
	client    *http.Client
	dataDir   string
	runDir    string
	leftovers []string
}

func projectRoot() string {
	if r := os.Getenv("SANDBOXD_ROOT"); r != "" {
		abs, _ := filepath.Abs(r)
		return abs
	}
	wd, _ := os.Getwd()
	abs, _ := filepath.Abs(wd)
	return abs
}

func newHarness(warm map[string]int) *harness {
	root := projectRoot()
	dataDir, err := os.MkdirTemp("", "sandboxd_bench_go_")
	if err != nil {
		log.Fatal(err)
	}
	a, err := app.New(app.Options{
		DataDir:       dataDir,
		RuntimeName:   "cloud-hypervisor",
		ProjectRoot:   root,
		WarmPoolSizes: warm,
	})
	if err != nil {
		log.Fatalf("init app: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Handler: httpapi.NewHandler(a)}
	go func() { _ = srv.Serve(ln) }()
	h := &harness{
		a:       a,
		srv:     srv,
		base:    "http://" + ln.Addr().String(),
		client:  &http.Client{Timeout: 120 * time.Second},
		dataDir: dataDir,
		runDir:  filepath.Join(root, "run"),
	}
	h.mustDo("POST", "/workspaces", map[string]any{"id": "bench"}, nil, 201)
	h.mustDoRaw("PUT", "/workspaces/bench/files?path=plan.md", []byte("# Plan\n1. preprocess assets\n2. render frame 42\n"), 200)
	return h
}

func (h *harness) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.srv.Shutdown(ctx)
	h.a.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(h.runDir)
		if err != nil || len(entries) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if entries, err := os.ReadDir(h.runDir); err == nil {
		for _, e := range entries {
			h.leftovers = append(h.leftovers, e.Name())
		}
		sort.Strings(h.leftovers)
	}
	_ = os.RemoveAll(h.dataDir)
}

func (h *harness) do(method, path string, body any, out any) (int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.base+path, r)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s: %w (body=%s)", method, path, err, string(data))
		}
	}
	return resp.StatusCode, nil
}

func (h *harness) doRaw(method, path string, body []byte, out any) (int, error) {
	req, err := http.NewRequest(method, h.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && len(data) > 0 {
		_ = json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

func (h *harness) mustDo(method, path string, body any, out any, want int) {
	status, err := h.do(method, path, body, out)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	if status != want {
		log.Fatalf("%s %s: status %d, want %d", method, path, status, want)
	}
}

func (h *harness) mustDoRaw(method, path string, body []byte, want int) {
	status, err := h.doRaw(method, path, body, nil)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	if status != want {
		log.Fatalf("%s %s: status %d, want %d", method, path, status, want)
	}
}

func (h *harness) exec(ws, cmd string) execResp {
	var resp execResp
	h.mustDo("POST", "/exec", map[string]any{"workspace": ws, "cmd": cmd}, &resp, 200)
	return resp
}

type poolSlot struct {
	Idle     int `json:"idle"`
	Target   int `json:"target"`
	Spawning int `json:"spawning"`
}

type poolResp struct {
	Pool map[string]poolSlot `json:"pool"`
}

func (h *harness) warmPool(timeout float64) bool {
	var resp struct {
		OK   bool                `json:"ok"`
		Pool map[string]poolSlot `json:"pool"`
	}
	h.mustDo("POST", "/pool/warm", map[string]any{"timeout": timeout}, &resp, 200)
	return resp.OK
}

func (h *harness) poolStatus() map[string]poolSlot {
	var resp poolResp
	h.mustDo("GET", "/pool", nil, &resp, 200)
	return resp.Pool
}

func extract(r execResp) row {
	return row{
		WarmHit:   r.WarmHit,
		ExitCode:  r.ExitCode,
		AttachMs:  r.Latency.AttachMs,
		FirstOut:  r.Latency.FirstOutputMs,
		ExecMs:    r.Latency.ExecMs,
		HandoffMs: r.Latency.HandoffMs,
		WallMs:    r.Latency.WallMs,
		Breakdown: r.AttachBreakdown,
	}
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

func summarize(vals []float64) map[string]any {
	if len(vals) == 0 {
		return map[string]any{"avg": nil, "p50": nil, "min": nil, "max": nil}
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	sum := 0.0
	for _, v := range sorted {
		sum += v
	}
	mid := sorted[len(sorted)/2]
	if len(sorted)%2 == 0 {
		mid = (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
	}
	return map[string]any{
		"avg": round2(sum / float64(len(sorted))),
		"p50": round2(mid),
		"min": round2(sorted[0]),
		"max": round2(sorted[len(sorted)-1]),
	}
}

func fmtPtr(p *float64) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprintf("%v", *p)
}

func printRows(title string, rows []row) {
	fmt.Println("\n" + strings.Repeat("=", 78))
	fmt.Println(title)
	fmt.Println(strings.Repeat("=", 78))
	for i, r := range rows {
		var keys []string
		for k := range r.Breakdown {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, r.Breakdown[k]))
		}
		bstr := ""
		if len(parts) > 0 {
			bstr = " breakdown=" + strings.Join(parts, ",")
		}
		fmt.Printf("  #%d warm_hit=%v exit=%d attach=%vms first_output=%sms exec=%vms handoff=%sms wall=%vms%s\n",
			i+1, r.WarmHit, r.ExitCode, r.AttachMs, fmtPtr(r.FirstOut), r.ExecMs, fmtPtr(r.HandoffMs), r.WallMs, bstr)
	}
	var attach, firstOut, execMs, handoff, wall []float64
	hits := 0
	for _, r := range rows {
		if r.WarmHit {
			hits++
		}
		attach = append(attach, r.AttachMs)
		if r.FirstOut != nil {
			firstOut = append(firstOut, *r.FirstOut)
		}
		execMs = append(execMs, r.ExecMs)
		if r.HandoffMs != nil {
			handoff = append(handoff, *r.HandoffMs)
		}
		wall = append(wall, r.WallMs)
	}
	summary := map[string]any{
		"attach_ms":       summarize(attach),
		"first_output_ms": summarize(firstOut),
		"exec_ms":         summarize(execMs),
		"handoff_ms":      summarize(handoff),
		"wall_ms":         summarize(wall),
		"warm_hits":       fmt.Sprintf("%d/%d", hits, len(rows)),
	}
	b, _ := json.Marshal(summary)
	fmt.Println("  summary:", string(b))
}

func main() {
	const n = 5

	// A. Cold boot baseline
	h := newHarness(nil)
	coldRows := make([]row, 0, n)
	for i := 0; i < n; i++ {
		coldRows = append(coldRows, extract(h.exec("bench", "cat plan.md")))
	}
	h.close()
	printRows(fmt.Sprintf("A. cold boot (no warm pool), %d sequential one-shot execs", n), coldRows)

	// B. Warm pool of 5, pre-warmed
	t0 := time.Now()
	h = newHarness(map[string]int{"cpu.small": n})
	ok := h.warmPool(60)
	warmupMs := round2(float64(time.Since(t0)) / float64(time.Millisecond))
	fmt.Printf("\n[B] warm pool size=%d filled in %vms (ok=%v)\n", n, warmupMs, ok)
	warmRows := make([]row, 0, n)
	for i := 0; i < n; i++ {
		warmRows = append(warmRows, extract(h.exec("bench", "cat plan.md")))
	}
	h.close()
	printRows(fmt.Sprintf("B. warm pool (size=%d, pre-warmed), %d sequential one-shot execs", n, n), warmRows)

	// C. Replenishment time
	h = newHarness(map[string]int{"cpu.small": 2})
	h.warmPool(60)
	_ = h.exec("bench", "cat plan.md")
	tRefill := time.Now()
	for {
		st := h.poolStatus()["cpu.small"]
		if st.Idle >= 2 && st.Spawning == 0 {
			break
		}
		if time.Since(tRefill) > 30*time.Second {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	refillMs := round2(float64(time.Since(tRefill)) / float64(time.Millisecond))
	h.close()
	fmt.Printf("\n[C] replenish one slot (pool size=2) after one-shot exec: %vms\n", refillMs)

	// D. Burst of 4 concurrent requests against a pool of 2
	h = newHarness(map[string]int{"cpu.small": 2})
	h.warmPool(60)
	tBurst := time.Now()
	burstRows := make([]row, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			burstRows[idx] = extract(h.exec("bench", "cat plan.md"))
		}(i)
	}
	wg.Wait()
	burstWall := round2(float64(time.Since(tBurst)) / float64(time.Millisecond))
	h.close()
	fmt.Printf("\n[D] burst wall time for 4 concurrent requests: %vms\n", burstWall)
	printRows("D. burst: 4 concurrent requests vs warm pool size=2", burstRows)

	fmt.Println("\n" + strings.Repeat("=", 78))
	fmt.Println("Final check: run dir leftovers")
	fmt.Println(strings.Repeat("=", 78))
	fmt.Printf("run_dir: %s leftovers: %v\n", h.runDir, h.leftovers)
}
