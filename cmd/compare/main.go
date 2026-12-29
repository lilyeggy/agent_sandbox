package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-sandbox/internal/app"
	"agent-sandbox/internal/httpapi"
)

const planContent = "# Plan\n1. preprocess assets\n2. render frame 42\n"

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

type summary struct {
	Attach  map[string]any `json:"attach_ms"`
	First   map[string]any `json:"first_output_ms"`
	Exec    map[string]any `json:"exec_ms"`
	Handoff map[string]any `json:"handoff_ms"`
	Wall    map[string]any `json:"wall_ms"`
	Hits    string         `json:"warm_hits,omitempty"`
}

func round2(v float64) float64   { return float64(int64(v*100+0.5)) / 100 }
func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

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

func summarizeRows(rows []row) summary {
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
	s := summary{
		Attach:  summarize(attach),
		First:   summarize(firstOut),
		Exec:    summarize(execMs),
		Handoff: summarize(handoff),
		Wall:    summarize(wall),
	}
	if hits > 0 {
		s.Hits = fmt.Sprintf("%d/%d", hits, len(rows))
	}
	return s
}

func fmtPtr(p *float64) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprintf("%v", *p)
}

func printRows(title string, rows []row) {
	fmt.Println("\n" + strings.Repeat("=", 86))
	fmt.Println(title)
	fmt.Println(strings.Repeat("=", 86))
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
	b, _ := json.Marshal(summarizeRows(rows))
	fmt.Println("  summary:", string(b))
}

// ---------------------------------------------------------------------------
// Our sandboxd harness (Cloud Hypervisor + virtiofs)
// ---------------------------------------------------------------------------

type ourHarness struct {
	a         *app.App
	srv       *http.Server
	base      string
	client    *http.Client
	rootDir   string
	runDir    string
	workspace string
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

func newOurHarness(rootDir string, warm map[string]int) *ourHarness {
	root := projectRoot()
	a, err := app.New(app.Options{
		DataDir:       rootDir,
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
	return &ourHarness{
		a:         a,
		srv:       srv,
		base:      "http://" + ln.Addr().String(),
		client:    &http.Client{Timeout: 120 * time.Second},
		rootDir:   rootDir,
		runDir:    filepath.Join(root, "run"),
		workspace: filepath.Join(rootDir, "workspaces", "bench"),
	}
}

func (h *ourHarness) close() {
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
}

func (h *ourHarness) do(method, path string, body any, out any) (int, error) {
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

func (h *ourHarness) mustDo(method, path string, body any, out any, want int) {
	status, err := h.do(method, path, body, out)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	if status != want {
		log.Fatalf("%s %s: status %d, want %d", method, path, status, want)
	}
}

func (h *ourHarness) exec(ws, cmd string) execResp {
	var resp execResp
	h.mustDo("POST", "/exec", map[string]any{"workspace": ws, "cmd": cmd}, &resp, 200)
	return resp
}

type poolSlot struct {
	Idle        int `json:"idle"`
	Target      int `json:"target"`
	Spawning    int `json:"spawning"`
	Hot         int `json:"hot"`
	HotSpawning int `json:"hot_spawning"`
}

type poolResp struct {
	Pool map[string]poolSlot `json:"pool"`
}

func (h *ourHarness) warmPool(timeout float64) bool {
	var resp struct {
		OK   bool                `json:"ok"`
		Pool map[string]poolSlot `json:"pool"`
	}
	h.mustDo("POST", "/pool/warm", map[string]any{"timeout": timeout}, &resp, 200)
	return resp.OK
}

func (h *ourHarness) poolStatus() map[string]poolSlot {
	var resp poolResp
	h.mustDo("GET", "/pool", nil, &resp, 200)
	return resp.Pool
}

func (h *ourHarness) waitHot(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := h.poolStatus()["cpu.small"]
		if st.Hot >= 1 && st.HotSpawning == 0 {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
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

func runOursCold(rootDir string) []row {
	h := newOurHarness(rootDir, nil)
	rows := make([]row, 0, 5)
	for i := 0; i < 5; i++ {
		rows = append(rows, extract(h.exec("bench", "cat plan.md")))
	}
	h.close()
	return rows
}

func runOursWarm(rootDir string) ([]row, float64) {
	t0 := time.Now()
	h := newOurHarness(rootDir, map[string]int{"cpu.small": 5})
	h.warmPool(60)
	warmup := round2(ms(time.Since(t0)))
	rows := make([]row, 0, 5)
	for i := 0; i < 5; i++ {
		rows = append(rows, extract(h.exec("bench", "cat plan.md")))
	}
	h.close()
	return rows, warmup
}

func runOursHot(rootDir string) ([]row, float64) {
	t0 := time.Now()
	h := newOurHarness(rootDir, map[string]int{"cpu.small": 10})
	h.warmPool(60)
	warmup := round2(ms(time.Since(t0)))
	// First generic-warm exec triggers EnsureHot for the workspace.
	_ = h.exec("bench", "cat plan.md")
	if !h.waitHot(10 * time.Second) {
		log.Fatal("hot view was not prepared within 10s")
	}
	rows := make([]row, 0, 5)
	for i := 0; i < 5; i++ {
		r := extract(h.exec("bench", "cat plan.md"))
		rows = append(rows, r)
		if i < 4 && !h.waitHot(10*time.Second) {
			log.Fatalf("hot view was not replenished before iteration %d", i+2)
		}
	}
	h.close()
	return rows, warmup
}

// ---------------------------------------------------------------------------
// Docker API harness (runc / gVisor runsc), no CLI overhead
// ---------------------------------------------------------------------------

type dockerClient struct {
	sock  string
	httpc *http.Client
}

func newDockerClient(sock string) *dockerClient {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}
	return &dockerClient{sock: sock, httpc: &http.Client{Transport: tr, Timeout: 120 * time.Second}}
}

func (d *dockerClient) doJSON(method, path string, body any, out any) (int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://docker"+path, r)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.httpc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("%s %s: status %d body=%s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s: %w (body=%s)", method, path, err, string(data))
		}
	}
	return resp.StatusCode, nil
}

func (d *dockerClient) hijack(method, path string, body any) (net.Conn, *bufio.Reader, error) {
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
	}
	conn, err := net.DialTimeout("unix", d.sock, 10*time.Second)
	if err != nil {
		return nil, nil, err
	}
	req := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		method, path, len(b))
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, nil, err
	}
	if len(b) > 0 {
		if _, err := conn.Write(b); err != nil {
			conn.Close()
			return nil, nil, err
		}
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		conn.Close()
		return nil, nil, fmt.Errorf("hijack %s: status %d body=%s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return conn, br, nil
}

type createResp struct {
	ID string `json:"Id"`
}

func (d *dockerClient) createContainer(name, image, runtimeName, wsPath string) (string, error) {
	body := map[string]any{
		"Image":      image,
		"Cmd":        []string{"sleep", "infinity"},
		"WorkingDir": "/workspace",
		"HostConfig": map[string]any{
			"Binds":       []string{wsPath + ":/workspace:rw"},
			"NetworkMode": "none",
			"NanoCpus":    int64(1_000_000_000),
			"Memory":      int64(512 * 1024 * 1024),
			"Runtime":     runtimeName,
		},
	}
	var out createResp
	status, err := d.doJSON("POST", "/v1.44/containers/create?name="+url.QueryEscape(name), body, &out)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("create %s: status %d", name, status)
	}
	return out.ID, nil
}

func (d *dockerClient) startContainer(id string) error {
	status, err := d.doJSON("POST", "/v1.44/containers/"+url.PathEscape(id)+"/start", nil, nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusNotModified {
		return fmt.Errorf("start %s: status %d", id, status)
	}
	return nil
}

func (d *dockerClient) removeContainer(id string) error {
	status, err := d.doJSON("DELETE", "/v1.44/containers/"+url.PathEscape(id)+"?force=1", nil, nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusNotFound {
		return fmt.Errorf("remove %s: status %d", id, status)
	}
	return nil
}

func readDockerFrame(br *bufio.Reader) (byte, []byte, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(hdr[4:8])
	if size == 0 {
		return hdr[0], nil, nil
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(br, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}

type execResult struct {
	FirstOut *float64
	ExecMs   float64
	ExitCode int
	Stdout   string
	Stderr   string
}

func (d *dockerClient) waitExecExit(id string) (int, error) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var info struct {
			Running  bool `json:"Running"`
			ExitCode int  `json:"ExitCode"`
		}
		status, err := d.doJSON("GET", "/v1.44/exec/"+url.PathEscape(id)+"/json", nil, &info)
		if err == nil && status == http.StatusOK && !info.Running {
			return info.ExitCode, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return -1, fmt.Errorf("exec %s did not finish", id)
}

func (d *dockerClient) execCat(containerID string) (execResult, error) {
	var res execResult
	body := map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Detach":       false,
		"Tty":          false,
		"Cmd":          []string{"cat", "plan.md"},
		"WorkingDir":   "/workspace",
	}
	var er struct {
		ID string `json:"Id"`
	}
	status, err := d.doJSON("POST", "/v1.44/containers/"+url.PathEscape(containerID)+"/exec", body, &er)
	if err != nil {
		return res, err
	}
	if status != http.StatusCreated {
		return res, fmt.Errorf("exec create %s: status %d", containerID, status)
	}
	t0 := time.Now()
	conn, br, err := d.hijack("POST", "/v1.44/exec/"+url.PathEscape(er.ID)+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return res, err
	}
	defer conn.Close()
	var stdout, stderr bytes.Buffer
	for {
		typ, payload, err := readDockerFrame(br)
		if err != nil {
			if err == io.EOF {
				break
			}
			return res, err
		}
		if len(payload) == 0 {
			continue
		}
		if res.FirstOut == nil {
			v := round2(ms(time.Since(t0)))
			res.FirstOut = &v
		}
		switch typ {
		case 1:
			stdout.Write(payload)
		case 2:
			stderr.Write(payload)
		}
	}
	res.ExecMs = round2(ms(time.Since(t0)))
	res.Stdout = stdout.String()
	res.Stderr = stderr.String()
	exit, err := d.waitExecExit(er.ID)
	if err != nil {
		return res, err
	}
	res.ExitCode = exit
	return res, nil
}

func checkOutput(res execResult, runtimeName string) error {
	if res.ExitCode != 0 {
		return fmt.Errorf("%s exit=%d stderr=%q", runtimeName, res.ExitCode, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "preprocess assets") {
		return fmt.Errorf("%s stdout missing plan content: %q", runtimeName, res.Stdout)
	}
	return nil
}

func runContainerCold(d *dockerClient, runtimeName, wsPath string, n int) []row {
	rows := make([]row, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("compare-%s-%d-%d-%d", runtimeName, os.Getpid(), time.Now().UnixNano(), i)
		t0 := time.Now()
		id, err := d.createContainer(name, "ubuntu:24.04", runtimeName, wsPath)
		if err != nil {
			log.Fatalf("cold %s create: %v", runtimeName, err)
		}
		if err := d.startContainer(id); err != nil {
			_ = d.removeContainer(id)
			log.Fatalf("cold %s start: %v", runtimeName, err)
		}
		attachMs := round2(ms(time.Since(t0)))
		res, err := d.execCat(id)
		if err != nil {
			_ = d.removeContainer(id)
			log.Fatalf("cold %s exec: %v", runtimeName, err)
		}
		if err := checkOutput(res, runtimeName); err != nil {
			_ = d.removeContainer(id)
			log.Fatal(err)
		}
		tHandoff := time.Now()
		if err := d.removeContainer(id); err != nil {
			log.Fatalf("cold %s remove: %v", runtimeName, err)
		}
		handoffMs := round2(ms(time.Since(tHandoff)))
		rows = append(rows, row{
			WarmHit:   false,
			ExitCode:  res.ExitCode,
			AttachMs:  attachMs,
			FirstOut:  res.FirstOut,
			ExecMs:    res.ExecMs,
			HandoffMs: &handoffMs,
			WallMs:    round2(ms(time.Since(t0))),
		})
	}
	return rows
}

func runContainerPrestarted(d *dockerClient, runtimeName, wsPath string, n int) ([]row, float64) {
	ids := make([]string, n)
	cleanup := func() {
		for _, id := range ids {
			if id != "" {
				_ = d.removeContainer(id)
			}
		}
	}
	tPre := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("compare-hot-%s-%d-%d-%d", runtimeName, os.Getpid(), time.Now().UnixNano(), i)
			id, err := d.createContainer(name, "ubuntu:24.04", runtimeName, wsPath)
			if err != nil {
				errCh <- fmt.Errorf("hot %s create: %w", runtimeName, err)
				return
			}
			ids[i] = id
			if err := d.startContainer(id); err != nil {
				errCh <- fmt.Errorf("hot %s start: %w", runtimeName, err)
			}
		}(i)
	}
	wg.Wait()
	prestartMs := round2(ms(time.Since(tPre)))
	select {
	case err := <-errCh:
		cleanup()
		log.Fatal(err)
	default:
	}
	// Let pre-started containers settle, mirroring idle warm-pool VMs.
	time.Sleep(200 * time.Millisecond)
	rows := make([]row, 0, n)
	for i, id := range ids {
		t0 := time.Now()
		res, err := d.execCat(id)
		if err != nil {
			cleanup()
			log.Fatalf("hot %s exec: %v", runtimeName, err)
		}
		if err := checkOutput(res, runtimeName); err != nil {
			cleanup()
			log.Fatal(err)
		}
		tHandoff := time.Now()
		if err := d.removeContainer(id); err != nil {
			log.Fatalf("hot %s remove: %v", runtimeName, err)
		}
		handoffMs := round2(ms(time.Since(tHandoff)))
		ids[i] = ""
		rows = append(rows, row{
			WarmHit:   true,
			ExitCode:  res.ExitCode,
			AttachMs:  0,
			FirstOut:  res.FirstOut,
			ExecMs:    res.ExecMs,
			HandoffMs: &handoffMs,
			WallMs:    round2(ms(time.Since(t0))),
		})
	}
	return rows, prestartMs
}

// ---------------------------------------------------------------------------

func summaryValue(s map[string]any, key string) any {
	if s == nil {
		return nil
	}
	return s[key]
}

func printTable(results map[string]struct {
	Cold []row
	Hot  []row
}, order []string) {
	fmt.Println("\n" + strings.Repeat("=", 86))
	fmt.Println("COMPARISON (same workspace dir, same command `cat plan.md`, 1 vCPU / 512MB)")
	fmt.Println(strings.Repeat("=", 86))
	fmt.Printf("%-14s | %-30s | %-30s\n", "system", "COLD: attach / first_out / wall", "PRE-STARTED: attach / first_out / wall")
	fmt.Println(strings.Repeat("-", 86))
	for _, name := range order {
		r := results[name]
		cs := summarizeRows(r.Cold)
		hs := summarizeRows(r.Hot)
		cell := func(s summary) string {
			return fmt.Sprintf("%v / %v / %v",
				summaryValue(s.Attach, "avg"),
				summaryValue(s.First, "avg"),
				summaryValue(s.Wall, "avg"))
		}
		fmt.Printf("%-14s | %-30s | %-30s\n", name, cell(cs), cell(hs))
	}
	fmt.Println("\nAll values are avg milliseconds; wall includes attach + exec + handoff.")
}

func main() {
	rootDir, err := os.MkdirTemp("", "sandbox_compare_")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(rootDir)
	_ = os.Chmod(rootDir, 0o755)
	wsDir := filepath.Join(rootDir, "workspaces", "bench")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "plan.md"), []byte(planContent), 0o644); err != nil {
		log.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(rootDir, "workspaces"), 0o755)

	fmt.Printf("shared workspace: %s\n", wsDir)

	results := map[string]struct {
		Cold []row
		Hot  []row
	}{}
	order := []string{"ours", "runc", "gvisor"}

	coldOurs := runOursCold(rootDir)
	printRows("ours (Cloud Hypervisor + virtiofs) — COLD, 5 sequential", coldOurs)

	warmOurs, warmupOurs := runOursWarm(rootDir)
	fmt.Printf("\n[ours] warm pool size=5 filled in %vms\n", warmupOurs)
	printRows("ours (Cloud Hypervisor + virtiofs) — WARM POOL size=5, 5 sequential", warmOurs)

	hotOurs, warmupHot := runOursHot(rootDir)
	fmt.Printf("\n[ours] hot-view pool size=10 filled in %vms (first generic exec triggers hot view)\n", warmupHot)
	printRows("ours (Cloud Hypervisor + virtiofs) — HOT VIEW (pre-attached workspace), 5 sequential", hotOurs)

	d := newDockerClient("/var/run/docker.sock")
	coldRunc := runContainerCold(d, "runc", wsDir, 5)
	printRows("runc (Docker API, bind mount) — COLD, 5 sequential", coldRunc)
	hotRunc, preRunc := runContainerPrestarted(d, "runc", wsDir, 5)
	fmt.Printf("\n[runc] 5 pre-started containers in %vms (parallel)\n", preRunc)
	printRows("runc (Docker API, bind mount) — PRE-STARTED, 5 sequential", hotRunc)

	coldGvisor := runContainerCold(d, "runsc", wsDir, 5)
	printRows("gVisor runsc (Docker API, bind mount) — COLD, 5 sequential", coldGvisor)
	hotGvisor, preGvisor := runContainerPrestarted(d, "runsc", wsDir, 5)
	fmt.Printf("\n[gvisor] 5 pre-started containers in %vms (parallel)\n", preGvisor)
	printRows("gVisor runsc (Docker API, bind mount) — PRE-STARTED, 5 sequential", hotGvisor)

	results["ours"] = struct {
		Cold []row
		Hot  []row
	}{Cold: coldOurs, Hot: hotOurs}
	results["runc"] = struct {
		Cold []row
		Hot  []row
	}{Cold: coldRunc, Hot: hotRunc}
	results["gvisor"] = struct {
		Cold []row
		Hot  []row
	}{Cold: coldGvisor, Hot: hotGvisor}

	printTable(results, order)

	// Check run dir leftovers after our app closed.
	runDir := filepath.Join(projectRoot(), "run")
	if entries, err := os.ReadDir(runDir); err == nil {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		fmt.Printf("\nrun dir leftovers: %v\n", names)
	}
}
