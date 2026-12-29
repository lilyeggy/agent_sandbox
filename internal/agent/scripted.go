package agent

import (
	"context"
	"fmt"
	"strings"

	"agent-sandbox/internal/workspace"
)

// ScriptedResult is the outcome of the deterministic agent run.
type ScriptedResult struct {
	Workspace        string
	ToolCalls        int
	ConflictObserved bool
	FinalState       workspace.AgentState
	Result           string
}

func noAttachedCompute(ctx context.Context, c *Client) error {
	computes, err := c.ListComputes(ctx)
	if err != nil {
		return err
	}
	for _, comp := range computes {
		if comp.State == "attached" || comp.State == "detaching" {
			return fmt.Errorf("compute %s is still %s", comp.ID, comp.State)
		}
	}
	return nil
}

// RunDeterministic runs a scripted coding-agent workflow without any LLM.
// It treats the workspace (files + .agent/state.json) as the agent's durable
// state and verifies the semantics across the API face, the mount face,
// one-shot execs, spec switches, and a concurrent state writer conflict.
func RunDeterministic(ctx context.Context, c *Client, ws string) (ScriptedResult, error) {
	res := ScriptedResult{Workspace: ws}

	// 0. Start with a create-only state document, so a second writer cannot
	// silently clobber the initial agent state.
	st, err := c.PutState(ctx, ws, map[string]any{
		"agent": "deterministic",
		"goal":  "fix calc.sh and write result.txt",
		"phase": "planning",
		"step":  0,
		"notes": []any{"start"},
	}, "", "*")
	if err != nil {
		return res, fmt.Errorf("init state: %w", err)
	}

	// 1. API-only orientation: no compute is needed to inspect state/files.
	if err := noAttachedCompute(ctx, c); err != nil {
		return res, fmt.Errorf("before first tool call: %w", err)
	}
	plan, err := c.ReadFile(ctx, ws, "plan.md")
	if err != nil {
		return res, fmt.Errorf("read plan: %w", err)
	}
	if !strings.Contains(string(plan), "fix calc") {
		return res, fmt.Errorf("unexpected plan: %q", plan)
	}
	if _, err := c.Tree(ctx, ws, ""); err != nil {
		return res, fmt.Errorf("tree: %w", err)
	}

	// 2. Tool call 1: one-shot compute reads the plan and writes a log through
	// the mount face. The compute is destroyed before the call returns.
	tool1 := `mkdir -p work && echo read-plan > work/log.txt && cat plan.md`
	exec1, err := c.Exec(ctx, ws, tool1, "cpu.small")
	if err != nil {
		return res, fmt.Errorf("tool call 1: %w", err)
	}
	res.ToolCalls++
	if exec1.ExitCode != 0 || !strings.Contains(exec1.Stdout, "fix calc") {
		return res, fmt.Errorf("tool call 1 failed: exit=%d stderr=%q", exec1.ExitCode, exec1.Stderr)
	}
	if err := noAttachedCompute(ctx, c); err != nil {
		return res, fmt.Errorf("after tool call 1: %w", err)
	}
	log, err := c.ReadFile(ctx, ws, "work/log.txt")
	if err != nil || strings.TrimSpace(string(log)) != "read-plan" {
		return res, fmt.Errorf("API read work/log.txt = %q err=%v", log, err)
	}

	// 3. Agent advances its own state via PATCH + ETag.
	st, err = c.PatchState(ctx, ws, map[string]any{
		"phase": "editing",
		"step":  1,
		"notes": []any{"read plan", "ran tool 1"},
	}, st.ETag)
	if err != nil {
		return res, fmt.Errorf("state patch after tool 1: %w", err)
	}

	// 4. Simulate a concurrent external writer. The agent's stale ETag must
	// conflict; it re-reads state and retries its patch instead of overwriting.
	second := New(c.BaseURL)
	st2, err := second.PatchState(ctx, ws, map[string]any{"external": "writer-note"}, st.ETag)
	if err != nil {
		return res, fmt.Errorf("second writer patch: %w", err)
	}
	if _, err := c.PatchState(ctx, ws, map[string]any{"step": 2}, st.ETag); err == nil {
		return res, fmt.Errorf("expected stale ETag conflict")
	} else if !IsConflict(err) {
		return res, fmt.Errorf("expected state_conflict, got %v", err)
	}
	res.ConflictObserved = true
	st, err = c.GetState(ctx, ws)
	if err != nil {
		return res, fmt.Errorf("re-read state: %w", err)
	}
	if st.ETag != st2.ETag {
		return res, fmt.Errorf("re-read etag %s != second writer etag %s", st.ETag, st2.ETag)
	}
	st, err = c.PatchState(ctx, ws, map[string]any{
		"step":  2,
		"notes": []any{"read plan", "ran tool 1", "resolved conflict"},
	}, st.ETag)
	if err != nil {
		return res, fmt.Errorf("retry patch: %w", err)
	}

	// 5. Tool call 2: a different spec (cpu.large) attaches to the SAME
	// workspace, reads .agent/state.json through the mount, fixes calc.sh and
	// writes result.txt. The compute is destroyed again.
	tool2 := `grep -q writer-note .agent/state.json && ` +
		`printf '%s\n' '#!/bin/sh' 'echo $(( $1 + $2 ))' > calc.sh && ` +
		`chmod +x calc.sh && ./calc.sh 3 4 > result.txt && echo fixed >> work/log.txt`
	exec2, err := c.Exec(ctx, ws, tool2, "cpu.large")
	if err != nil {
		return res, fmt.Errorf("tool call 2: %w", err)
	}
	res.ToolCalls++
	if exec2.ExitCode != 0 {
		return res, fmt.Errorf("tool call 2 failed: exit=%d stderr=%q", exec2.ExitCode, exec2.Stderr)
	}
	if err := noAttachedCompute(ctx, c); err != nil {
		return res, fmt.Errorf("after tool call 2: %w", err)
	}
	result, err := c.ReadFile(ctx, ws, "result.txt")
	if err != nil || strings.TrimSpace(string(result)) != "7" {
		return res, fmt.Errorf("API read result.txt = %q err=%v", result, err)
	}
	calc, err := c.ReadFile(ctx, ws, "calc.sh")
	if err != nil || !strings.Contains(string(calc), "$1 + $2") {
		return res, fmt.Errorf("calc.sh not fixed: %q err=%v", calc, err)
	}

	st, err = c.PatchState(ctx, ws, map[string]any{
		"phase":  "done",
		"step":   3,
		"result": "result.txt",
		"answer": 7,
	}, st.ETag)
	if err != nil {
		return res, fmt.Errorf("final state patch: %w", err)
	}

	// 6. Explicit attach -> exec -> detach -> re-attach with another spec.
	// State written through the API is visible in the guest mount each time.
	id1, err := c.Attach(ctx, ws, "cpu.small")
	if err != nil {
		return res, fmt.Errorf("attach cpu.small: %w", err)
	}
	on1, err := c.ExecOn(ctx, id1, `cat .agent/state.json && echo --- && cat result.txt`)
	if err != nil {
		return res, fmt.Errorf("exec on cpu.small: %w", err)
	}
	res.ToolCalls++
	if err := c.Detach(ctx, id1); err != nil {
		return res, fmt.Errorf("detach cpu.small: %w", err)
	}
	if on1.ExitCode != 0 || !strings.Contains(on1.Stdout, `"phase":"done"`) || !strings.Contains(on1.Stdout, "7") {
		return res, fmt.Errorf("cpu.small saw unexpected state/result: %+v", on1)
	}

	id2, err := c.Attach(ctx, ws, "cpu.large")
	if err != nil {
		return res, fmt.Errorf("attach cpu.large: %w", err)
	}
	on2, err := c.ExecOn(ctx, id2, `cat result.txt`)
	if err != nil {
		return res, fmt.Errorf("exec on cpu.large: %w", err)
	}
	res.ToolCalls++
	if err := c.Detach(ctx, id2); err != nil {
		return res, fmt.Errorf("detach cpu.large: %w", err)
	}
	if on2.ExitCode != 0 || strings.TrimSpace(on2.Stdout) != "7" {
		return res, fmt.Errorf("cpu.large saw unexpected result: %+v", on2)
	}

	// 7. Zero-compute final verification: workspace and state are still here.
	if err := noAttachedCompute(ctx, c); err != nil {
		return res, fmt.Errorf("final compute check: %w", err)
	}
	st, err = c.GetState(ctx, ws)
	if err != nil {
		return res, fmt.Errorf("final get state: %w", err)
	}
	if st.State["phase"] != "done" || st.State["result"] != "result.txt" || st.State["external"] != "writer-note" {
		return res, fmt.Errorf("unexpected final state: %+v", st.State)
	}
	if _, notModified, err := c.GetStateConditional(ctx, ws, st.ETag); err != nil || !notModified {
		return res, fmt.Errorf("conditional GET etag=%s: notModified=%v err=%v", st.ETag, notModified, err)
	}
	tree, err := c.Tree(ctx, ws, "")
	if err != nil {
		return res, fmt.Errorf("final tree: %w", err)
	}
	foundState, foundResult := false, false
	for _, e := range tree {
		if e.Path == workspace.StatePath {
			foundState = true
		}
		if e.Path == "result.txt" {
			foundResult = true
		}
	}
	if !foundState || !foundResult {
		return res, fmt.Errorf("final tree missing state/result: %+v", tree)
	}
	res.FinalState = st
	res.Result = "7"
	return res, nil
}
