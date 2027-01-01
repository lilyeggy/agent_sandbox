package compute

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/apierr"
	"agent-sandbox/internal/metrics"
	"agent-sandbox/internal/runtime"
	"agent-sandbox/internal/workspace"
)

func newLocalTestManager(t *testing.T, warm map[string]int) (*Manager, *workspace.Store) {
	t.Helper()
	store, err := workspace.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, runtime.NewLocalRuntime(), &metrics.Metrics{}, warm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	return mgr, store
}

func TestExecOnceReadsWorkspaceAndReturnsCapacity(t *testing.T) {
	mgr, store := newLocalTestManager(t, nil)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write("w1", "plan.md", []byte("# Plan\n1. preprocess\n2. render\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := mgr.ExecRequest(context.Background(), "w1", "", "cat plan.md", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 0 || !strings.Contains(resp.Stdout, "preprocess") {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.Attached {
		t.Fatal("one-shot exec should detach")
	}
	if resp.Latency.AttachMs <= 0 || resp.Latency.FirstOutputMs == nil || resp.Latency.HandoffMs == nil {
		t.Fatalf("latency = %+v", resp.Latency)
	}
	computes := mgr.ListComputes()
	if len(computes) != 1 || computes[0].State != "detached" {
		t.Fatalf("computes = %+v", computes)
	}
}

func TestMultiWriterNoExclusiveLease(t *testing.T) {
	mgr, store := newLocalTestManager(t, nil)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.ExecRequest(context.Background(), "w1", "", "echo held > lock.txt && cat lock.txt", nil, "", true, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Attached {
		t.Fatal("keep=true should stay attached")
	}
	cid := res.ComputeID
	if _, err := store.Write("w1", "external.txt", []byte("external edit")); err != nil {
		t.Fatalf("API write while attached should be allowed: %v", err)
	}
	res2, err := mgr.ExecRequest(context.Background(), "w1", "", "cat lock.txt external.txt", nil, "cpu.large", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if res2.ExitCode != 0 || !strings.Contains(res2.Stdout, "held") || !strings.Contains(res2.Stdout, "external edit") {
		t.Fatalf("second compute output = %q", res2.Stdout)
	}
	r, _, err := mgr.ExecOn(context.Background(), cid, "cat external.txt && echo live-from-vm > live.txt", nil, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode != 0 || !strings.Contains(r.Stdout, "external edit") {
		t.Fatalf("exec on attached: %+v", r)
	}
	data, err := store.Read("w1", "live.txt")
	if err != nil || strings.TrimSpace(string(data)) != "live-from-vm" {
		t.Fatalf("live.txt = %q err=%v", data, err)
	}
	if _, err := mgr.Detach(cid, nil); err != nil {
		t.Fatal(err)
	}
}

func TestGPUSpecRejectedAndBadRequests(t *testing.T) {
	mgr, store := newLocalTestManager(t, nil)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	_, err := mgr.ExecRequest(context.Background(), "w1", "", "echo hi", nil, "gpu.render", false, "", nil, nil, nil, time.Time{})
	var ae *apierr.Error
	if !errors.As(err, &ae) || ae.Status != 501 || ae.Code != "unsupported_spec" {
		t.Fatalf("gpu error = %v", err)
	}
	if len(mgr.ListComputes()) != 0 {
		t.Fatal("failed attach should not leave computes")
	}
	_, err = mgr.ExecRequest(context.Background(), "w1", "", "", nil, "", false, "", nil, nil, nil, time.Time{})
	if !errors.As(err, &ae) || ae.Status != 400 {
		t.Fatalf("bad request error = %v", err)
	}
	_, _, err = mgr.ExecOn(context.Background(), "cmp_missing", "echo hi", nil, "", nil, nil, nil)
	if !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("missing compute error = %v", err)
	}
	res, err := mgr.ExecRequest(context.Background(), "w1", "", "echo hi", nil, "", true, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Detach(res.ComputeID, nil); err != nil {
		t.Fatal(err)
	}
	_, _, err = mgr.ExecOn(context.Background(), res.ComputeID, "echo hi", nil, "", nil, nil, nil)
	if !errors.As(err, &ae) || ae.Status != 409 {
		t.Fatalf("detached compute error = %v", err)
	}
}

func TestLocalWarmPool(t *testing.T) {
	mgr, store := newLocalTestManager(t, map[string]int{"cpu.small": 1})
	if _, err := store.Create("wp"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write("wp", "a.txt", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if !mgr.WarmUp(5 * time.Second) {
		t.Fatal("warm up timed out")
	}
	if st := mgr.PoolStatus()["cpu.small"]; st.Idle != 1 {
		t.Fatalf("pool status = %+v", st)
	}
	res, err := mgr.ExecRequest(context.Background(), "wp", "", "cat a.txt", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.WarmHit || strings.TrimSpace(res.Stdout) != "hello" {
		t.Fatalf("resp = %+v", res)
	}
	if !mgr.WarmUp(5 * time.Second) {
		t.Fatal("replenish timed out")
	}
	res2, err := mgr.ExecRequest(context.Background(), "wp", "", "cat a.txt", nil, "", false, "", nil, nil, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.WarmHit {
		t.Fatal("expected second warm hit")
	}
}

func TestArgvAndTimeout(t *testing.T) {
	mgr, store := newLocalTestManager(t, nil)
	if _, err := store.Create("w1"); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.ExecRequest(context.Background(), "w1", "", "", []string{"/bin/sh", "-c", "echo argv-ok"}, "", false, "", nil, nil, nil, time.Time{})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "argv-ok" {
		t.Fatalf("argv exec: %+v err=%v", res, err)
	}
	timeout := 100 * time.Millisecond
	timed, err := mgr.ExecRequest(context.Background(), "w1", "", "sleep 1", nil, "", false, "", nil, &timeout, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !timed.TimedOut {
		t.Fatalf("expected timeout: %+v", timed)
	}
}
