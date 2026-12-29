package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-sandbox/internal/models"
)

type proc struct {
	cmd     *exec.Cmd
	exited  chan struct{}
	mu      sync.Mutex
	waitErr error
}

func startProc(cmd *exec.Cmd) (*proc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, exited: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.mu.Unlock()
		close(p.exited)
	}()
	return p, nil
}

func (p *proc) Exited() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func (p *proc) Terminate(timeout time.Duration) {
	if p == nil {
		return
	}
	select {
	case <-p.exited:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
		return
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
}

type cloudHandle struct {
	computeID string
	ch        *proc
	vsockSock string
	apiSock   string
	runDir    string
	guestPort int
	cid       int

	mu            sync.Mutex
	fs            *proc
	workspacePath string
	destroyed     bool
	lastAttach    map[string]float64
	execMu        sync.Mutex
}

func (h *cloudHandle) ComputeID() string { return h.computeID }
func (h *cloudHandle) PID() int {
	if h.ch == nil || h.ch.cmd == nil || h.ch.cmd.Process == nil {
		return 0
	}
	return h.ch.cmd.Process.Pid
}

func (h *cloudHandle) LastAttachTimings() map[string]float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]float64{}
	for k, v := range h.lastAttach {
		out[k] = v
	}
	return out
}

func (h *cloudHandle) Destroy() error {
	h.mu.Lock()
	if h.destroyed {
		h.mu.Unlock()
		return nil
	}
	h.destroyed = true
	ch := h.ch
	fs := h.fs
	h.fs = nil
	runDir := h.runDir
	h.mu.Unlock()

	ch.Terminate(2 * time.Second)
	fs.Terminate(2 * time.Second)
	_ = os.RemoveAll(runDir)
	return nil
}

func (h *cloudHandle) vsockConnect(timeout time.Duration) (net.Conn, *bufio.Reader, error) {
	conn, err := net.DialTimeout("unix", h.vsockSock, timeout)
	if err != nil {
		return nil, nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", h.guestPort); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if !strings.HasPrefix(line, "OK") {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("vsock handshake failed: %q", line)
	}
	return conn, r, nil
}

func (h *cloudHandle) ping(timeout time.Duration) bool {
	conn, r, err := h.vsockConnect(timeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	req, _ := json.Marshal(map[string]any{"v": 1, "type": "ping", "id": "boot"})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return false
	}
	line, err := r.ReadString('\n')
	if err != nil {
		return false
	}
	var msg struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(line), &msg) != nil {
		return false
	}
	return msg.Type == "pong"
}

func (h *cloudHandle) Exec(ctx context.Context, execID string, argv []string, opts ExecOptions) (ExecResult, error) {
	h.mu.Lock()
	destroyed := h.destroyed
	h.mu.Unlock()
	if destroyed {
		return ExecResult{}, fmt.Errorf("compute has been destroyed")
	}

	req := map[string]any{"v": 1, "type": "exec", "id": execID, "argv": argv}
	if opts.Cwd != "" {
		req["cwd"] = opts.Cwd
	}
	if len(opts.Env) > 0 {
		req["env"] = opts.Env
	}
	timeout := 60 * time.Second
	if opts.Timeout != nil {
		timeout = *opts.Timeout
		req["timeoutMs"] = int(timeout / time.Millisecond)
	}
	if opts.MaxOutputBytes != nil {
		req["maxOutputBytes"] = *opts.MaxOutputBytes
	}
	sockTimeout := timeout + 15*time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < sockTimeout {
			sockTimeout = remaining
		}
	}

	h.execMu.Lock()
	defer h.execMu.Unlock()

	tSend := time.Now()
	conn, r, err := h.vsockConnect(sockTimeout)
	if err != nil {
		return ExecResult{}, fmt.Errorf("vsock connect: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(sockTimeout))

	payload, _ := json.Marshal(req)
	if _, err := conn.Write(append(payload, '\n')); err != nil {
		return ExecResult{}, fmt.Errorf("vsock write: %w", err)
	}

	var outBuf, errBuf bytes.Buffer
	var firstOutput time.Time
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				return ExecResult{}, fmt.Errorf("guest agent closed connection during exec")
			}
			return ExecResult{}, fmt.Errorf("vsock read: %w", err)
		}
		var frame struct {
			Type      string `json:"type"`
			Stream    string `json:"stream"`
			Data      string `json:"data"`
			ExitCode  *int   `json:"exitCode"`
			TimedOut  bool   `json:"timedOut"`
			Truncated bool   `json:"truncated"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "exec_output":
			if firstOutput.IsZero() {
				firstOutput = time.Now()
			}
			data, err := base64.StdEncoding.DecodeString(frame.Data)
			if err != nil {
				return ExecResult{}, fmt.Errorf("bad base64 from guest: %w", err)
			}
			if frame.Stream == "stderr" {
				errBuf.Write(data)
			} else {
				outBuf.Write(data)
			}
		case "exec_result":
			ended := time.Now()
			exitCode := -1
			if frame.ExitCode != nil {
				exitCode = *frame.ExitCode
			}
			return ExecResult{
				Stdout:        outBuf.String(),
				Stderr:        errBuf.String(),
				ExitCode:      exitCode,
				TimedOut:      frame.TimedOut,
				Truncated:     frame.Truncated,
				StartedAt:     tSend,
				FirstOutputAt: firstOutput,
				EndedAt:       ended,
			}, nil
		case "error":
			return ExecResult{}, fmt.Errorf("guest agent error: %s", frame.Reason)
		}
	}
}

type CloudHypervisorRuntime struct {
	projectRoot  string
	chBin        string
	virtiofsdBin string
	kernel       string
	initramfs    string
	rootfsImage  string
	runDir       string
	bootTimeout  time.Duration
	guestPort    int

	cidMu   sync.Mutex
	nextCID int
}

func NewCloudHypervisorRuntime(projectRoot string) (*CloudHypervisorRuntime, error) {
	if projectRoot == "" {
		projectRoot = os.Getenv("SANDBOXD_ROOT")
	}
	if projectRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		projectRoot = wd
	}
	root, err := filepath.Abs(projectRoot)
	if err != nil {
		return nil, err
	}
	r := &CloudHypervisorRuntime{
		projectRoot:  root,
		chBin:        filepath.Join(root, "bin", "cloud-hypervisor"),
		virtiofsdBin: filepath.Join(root, "vendor", "virtiofsd", "usr", "libexec", "virtiofsd"),
		kernel:       filepath.Join(root, "vendor", "kernel", "boot", "vmlinuz-5.15.0-217-generic"),
		initramfs:    filepath.Join(root, "images", "initramfs.cpio.gz"),
		rootfsImage:  filepath.Join(root, "images", "rootfs.ext4"),
		runDir:       filepath.Join(root, "run"),
		bootTimeout:  20 * time.Second,
		guestPort:    5000,
		nextCID:      3,
	}
	for _, p := range []string{r.chBin, r.virtiofsdBin, r.kernel, r.initramfs, r.rootfsImage} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("missing runtime asset: %s", p)
		}
	}
	if err := os.MkdirAll(r.runDir, 0o755); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *CloudHypervisorRuntime) Name() string { return "cloud-hypervisor" }

func (r *CloudHypervisorRuntime) RunDir() string { return r.runDir }

func (r *CloudHypervisorRuntime) allocCID() int {
	r.cidMu.Lock()
	defer r.cidMu.Unlock()
	cid := r.nextCID
	r.nextCID++
	return cid
}

func (r *CloudHypervisorRuntime) copyRootfs(dst string) error {
	cmd := exec.Command("cp", "--reflink=auto", "--sparse=always", r.rootfsImage, dst)
	if err := cmd.Run(); err == nil {
		if _, statErr := os.Stat(dst); statErr == nil {
			return nil
		}
	}
	src, err := os.Open(r.rootfsImage)
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func readTail(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := info.Size() - maxBytes
	if start < 0 {
		start = 0
	}
	_, _ = f.Seek(start, io.SeekStart)
	data, _ := io.ReadAll(f)
	return string(data)
}

func (r *CloudHypervisorRuntime) apiPut(apiSock, path string, payload any, timeout time.Duration) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", apiSock)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: timeout}
	req, err := http.NewRequest(http.MethodPut, "http://localhost"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cloud-hypervisor API %s failed: HTTP %d %s", path, resp.StatusCode, string(respBody))
	}
	return nil
}

func cloudHypervisorArgs(kernel, initramfs, rootfsCopy string, memMB, vcpu, cid int, vsockSock, apiSock, serialLog string) []string {
	return []string{
		"--kernel", kernel,
		"--initramfs", initramfs,
		"--disk", fmt.Sprintf("path=%s,image_type=raw", rootfsCopy),
		"--memory", fmt.Sprintf("size=%dM,shared=on", memMB),
		"--cpus", fmt.Sprintf("boot=%d", vcpu),
		"--vsock", fmt.Sprintf("cid=%d,socket=%s", cid, vsockSock),
		"--api-socket", "path=" + apiSock,
		"--serial", "file=" + serialLog,
		"--console", "off",
		"--cmdline", "console=ttyS0",
	}
}

// addFSPath is the Cloud Hypervisor REST endpoint for virtio-fs hotplug.
// It must include the /api/v1 prefix; /vm.add-fs returns 404.
const addFSPath = "/api/v1/vm.add-fs"

func (r *CloudHypervisorRuntime) StartIdle(ctx context.Context, computeID string, spec models.Spec) (Handle, error) {
	if spec.Kind != "cpu" {
		return nil, fmt.Errorf("spec %q (kind=%s) is not supported: v1 has no GPU passthrough", spec.Name, spec.Kind)
	}
	runDir := filepath.Join(r.runDir, computeID)
	_ = os.RemoveAll(runDir)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, err
	}
	rootfsCopy := filepath.Join(runDir, "rootfs.ext4")
	vsockSock := filepath.Join(runDir, "vsock.sock")
	apiSock := filepath.Join(runDir, "api.sock")
	serialLog := filepath.Join(runDir, "serial.log")
	chLog := filepath.Join(runDir, "ch.log")

	fail := func(err error) (Handle, error) {
		_ = os.RemoveAll(runDir)
		return nil, err
	}
	if err := r.copyRootfs(rootfsCopy); err != nil {
		return fail(fmt.Errorf("copy rootfs: %w", err))
	}
	cid := r.allocCID()
	logFile, err := os.Create(chLog)
	if err != nil {
		return fail(err)
	}
	cmd := exec.Command(r.chBin, cloudHypervisorArgs(
		r.kernel, r.initramfs, rootfsCopy, spec.MemMB, spec.VCPU, cid, vsockSock, apiSock, serialLog,
	)...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	p, err := startProc(cmd)
	_ = logFile.Close()
	if err != nil {
		return fail(fmt.Errorf("start cloud-hypervisor: %w", err))
	}

	h := &cloudHandle{
		computeID: computeID,
		ch:        p,
		vsockSock: vsockSock,
		apiSock:   apiSock,
		runDir:    runDir,
		guestPort: r.guestPort,
		cid:       cid,
	}
	bootCtx, cancel := context.WithTimeout(ctx, r.bootTimeout)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if p.Exited() {
			msg := fmt.Sprintf("cloud-hypervisor exited early: %s serial: %s", readTail(chLog, 4000), readTail(serialLog, 1500))
			_ = h.Destroy()
			return nil, fmt.Errorf("%s", msg)
		}
		if h.ping(500 * time.Millisecond) {
			return h, nil
		}
		select {
		case <-bootCtx.Done():
			msg := fmt.Sprintf("guest agent not ready after %s: %s", r.bootTimeout, readTail(serialLog, 1500))
			_ = h.Destroy()
			return nil, fmt.Errorf("%s", msg)
		case <-ticker.C:
		}
	}
}

func (r *CloudHypervisorRuntime) AttachWorkspace(ctx context.Context, handle Handle, workspaceID, workspacePath string) (map[string]float64, error) {
	h, ok := handle.(*cloudHandle)
	if !ok {
		return nil, fmt.Errorf("unexpected handle type %T", handle)
	}
	h.mu.Lock()
	if h.workspacePath != "" {
		h.mu.Unlock()
		return nil, fmt.Errorf("workspace already attached to this compute")
	}
	if h.destroyed {
		h.mu.Unlock()
		return nil, fmt.Errorf("compute has been destroyed")
	}
	h.mu.Unlock()

	t0 := time.Now()
	fsSock := filepath.Join(h.runDir, "fs.sock")
	fsLog := filepath.Join(h.runDir, "virtiofsd.log")
	logFile, err := os.Create(fsLog)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(
		r.virtiofsdBin,
		"--shared-dir="+workspacePath,
		"--cache=never",
		"--socket-path="+fsSock,
		"--sandbox=none",
	)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	fp, err := startProc(cmd)
	_ = logFile.Close()
	if err != nil {
		return nil, fmt.Errorf("start virtiofsd: %w", err)
	}
	cleanup := func() { fp.Terminate(2 * time.Second) }

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(fsSock); err == nil {
			break
		}
		if fp.Exited() {
			cleanup()
			return nil, fmt.Errorf("virtiofsd exited early: %s", readTail(fsLog, 2000))
		}
		if time.Now().After(deadline) {
			cleanup()
			return nil, fmt.Errorf("virtiofsd socket did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t1 := time.Now()

	if err := r.apiPut(h.apiSock, addFSPath, map[string]string{"tag": "workspace", "socket": fsSock}, 5*time.Second); err != nil {
		cleanup()
		return nil, err
	}
	t2 := time.Now()

	mountTimeout := 5 * time.Second
	mountRes, err := h.Exec(ctx, "attach_mount_"+randHex(4), []string{"/bin/mount", "-t", "virtiofs", "workspace", "/workspace"}, ExecOptions{Cwd: "/", Timeout: &mountTimeout})
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("guest mount: %w", err)
	}
	t3 := time.Now()
	if mountRes.ExitCode != 0 {
		cleanup()
		return nil, fmt.Errorf("guest failed to mount workspace: %q", mountRes.Stderr)
	}

	timings := map[string]float64{
		"virtiofsd_ms": round2(float64(t1.Sub(t0)) / float64(time.Millisecond)),
		"hotplug_ms":   round2(float64(t2.Sub(t1)) / float64(time.Millisecond)),
		"mount_ms":     round2(float64(t3.Sub(t2)) / float64(time.Millisecond)),
	}
	h.mu.Lock()
	if h.destroyed {
		h.mu.Unlock()
		cleanup()
		return nil, fmt.Errorf("compute was destroyed during attach")
	}
	h.fs = fp
	h.workspacePath = workspacePath
	h.lastAttach = timings
	h.mu.Unlock()
	return timings, nil
}

func (r *CloudHypervisorRuntime) Start(ctx context.Context, computeID string, spec models.Spec, workspaceID, workspacePath string) (Handle, error) {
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

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
