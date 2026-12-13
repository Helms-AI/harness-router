package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanhelms/harness-router/internal/sessions"
	"github.com/ryanhelms/harness-router/internal/spi"
)

// Exercise the real session ledger and turn lifecycle without launching a CLI.
type invocationDriver func(context.Context, sessions.Spec, string) (sessions.Completion, error)

type invocationConversation struct {
	spec    sessions.Spec
	run     invocationDriver
	prompts []string
}

func (d invocationDriver) Open(_ context.Context, s sessions.Spec) (sessions.Conversation, error) {
	if s.Mode != "read-only" {
		return nil, sessions.ErrDenied
	}
	return &invocationConversation{spec: s, run: d}, nil
}

func (c *invocationConversation) ID() string { return "native-" + c.spec.SessionID }
func (c *invocationConversation) Close()     {}
func (c *invocationConversation) Run(ctx context.Context, prompt string, _ sessions.Hooks) (sessions.Completion, error) {
	c.prompts = append(c.prompts, prompt)
	return c.run(ctx, c.spec, strings.Join(c.prompts, " / "))
}

func invocationDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func invocationFixture(t *testing.T, driver invocationDriver) (*routerInvocationBackend, string) {
	t.Helper()
	home, cwd := invocationDir(t), invocationDir(t)
	def := "codex"
	listed := spi.AgentInvocationListTargetsResult{
		DefaultTarget: &def,
		Targets: []spi.AgentTargetInfo{
			{ID: "codex", Harness: "codex", Status: "ready", Model: "configured"},
			{ID: "claude", Harness: "claude", Status: "ready"},
			{ID: "gemini-neon", Harness: "antigravity", Status: "ready"},
			{ID: "offline", Harness: "claude", Status: "unavailable"},
		},
	}
	mgr, err := sessions.Open(home, sessions.Options{
		Driver:    driver,
		Authorize: func(context.Context, string, string, string) error { return nil },
		Resolve: func(_ context.Context, _, target string) (sessions.Target, error) {
			for _, info := range listed.Targets {
				if info.ID == target && info.Status == "ready" {
					return sessions.Target{Kind: info.Harness, Model: info.Model}, nil
				}
			}
			return sessions.Target{}, sessions.ErrUnavailable
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	backend := &routerInvocationBackend{home: home, prepare: func(_ context.Context, workspace string) (spi.AgentInvocationListTargetsResult, sessionCall, error) {
		return listed, func(ctx context.Context, r sessions.Request) (sessions.Response, error) {
			return mgr.Do(ctx, workspace, r)
		}, nil
	}}
	return backend, cwd
}

func TestSPIIndependentTurnsAndExactContinuation(t *testing.T) {
	var runs atomic.Int32
	b, cwd := invocationFixture(t, func(_ context.Context, s sessions.Spec, history string) (sessions.Completion, error) {
		runs.Add(1)
		return sessions.Completion{Final: s.Target.Kind + " " + history, Model: s.Target.Kind + "-actual"}, nil
	})
	p := InvocationProvider{Backend: b, Cwd: cwd}
	invoke := func(params spi.AgentInvocationInvokeTurnParams) spi.AgentInvocationInvokeTurnResult {
		t.Helper()
		line, err := json.Marshal(spi.WireRequestEnvelope[spi.AgentInvocationInvokeTurnParams]{
			SPI: spi.Version, ID: "test", Contract: spi.ContractAgentInvocation, Op: "invoke-turn", Params: params,
		})
		if err != nil {
			t.Fatal(err)
		}
		reply := p.handleLine(context.Background(), line)
		if !reply.OK || reply.Result == nil {
			t.Fatalf("invoke-turn failed: %v", reply.Error)
		}
		var result spi.AgentInvocationInvokeTurnResult
		if err := json.Unmarshal(*reply.Result, &result); err != nil {
			t.Fatal(err)
		}
		if !result.OK || result.SessionID == "" {
			t.Fatalf("missing completed turn: %+v", result)
		}
		return result
	}
	seen := map[string]bool{}
	for _, tc := range []struct{ alias, target, kind, prompt string }{
		{"claude-code", "claude", "claude", "amber"},
		{"codex", "codex", "codex", "silver"},
		{"antigravity", "gemini-neon", "antigravity", "green"},
	} {
		first := invoke(spi.AgentInvocationInvokeTurnParams{Target: &tc.alias, ReadOnly: true, Prompt: tc.prompt, TimeoutMs: 3000})
		if first.Target != tc.target || first.Model != tc.kind+"-actual" || first.Output != tc.kind+" "+tc.prompt || seen[first.SessionID] {
			t.Fatalf("incorrect first turn: %+v", first)
		}
		seen[first.SessionID] = true
		next := spi.AgentInvocationInvokeTurnParams{SessionID: &first.SessionID, ReadOnly: true, Prompt: "second", TimeoutMs: 3000}
		follow := invoke(next)
		if follow.SessionID != first.SessionID || follow.Target != tc.target || follow.Output != first.Output+" / second" {
			t.Fatalf("lost conversation: %+v", follow)
		}
		wrong := "claude"
		if tc.target == wrong {
			wrong = "codex"
		}
		next.Target = &wrong
		if result, err := b.InvokeTurn(context.Background(), cwd, next); err == nil && result.OK {
			t.Fatalf("changed target: %+v", result)
		}
		next.Target = nil
		next.ReadOnly = false
		if result, err := b.InvokeTurn(context.Background(), cwd, next); err == nil && result.OK {
			t.Fatalf("changed mode: %+v", result)
		}
		next.ReadOnly = true
		if result, err := b.InvokeTurn(context.Background(), invocationDir(t), next); err == nil && result.OK {
			t.Fatalf("changed workspace: %+v", result)
		}
	}
	if runs.Load() != 6 {
		t.Fatalf("unexpected dispatch count %d", runs.Load())
	}
}

func TestSPIRejectsProbesAndUnavailableTargets(t *testing.T) {
	var runs atomic.Int32
	b, cwd := invocationFixture(t, func(_ context.Context, _ sessions.Spec, _ string) (sessions.Completion, error) {
		runs.Add(1)
		return sessions.Completion{Final: "unexpected dispatch"}, nil
	})
	offline, unknown, wrongModel, target := "offline", "missing", "mismatch", "codex"
	for _, params := range []spi.AgentInvocationInvokeTurnParams{
		{Prompt: "TCK health ping", ReadOnly: true},
		{Prompt: "sample", Target: &offline, ReadOnly: true},
		{Prompt: "sample", Target: &unknown, ReadOnly: true},
		{Prompt: "sample", Target: &target, Model: &wrongModel, ReadOnly: true},
	} {
		result, err := b.InvokeTurn(context.Background(), cwd, params)
		if err == nil && result.OK {
			t.Fatalf("unexpected success: %+v", result)
		}
	}
	result, err := b.Fanout(context.Background(), cwd, spi.AgentInvocationFanoutParams{Targets: []string{"codex", "claude"}, Prompt: "TCK fanout ping", ReadOnly: true})
	if err == nil && result.Succeeded != 0 {
		t.Fatalf("unexpected probe result: %+v", result)
	}
	if runs.Load() != 0 {
		t.Fatalf("%d unexpected turns", runs.Load())
	}
}

func TestSPIInterruptsExpiredTurn(t *testing.T) {
	interrupted := make(chan struct{})
	b, cwd := invocationFixture(t, func(ctx context.Context, _ sessions.Spec, _ string) (sessions.Completion, error) {
		<-ctx.Done()
		close(interrupted)
		return sessions.Completion{}, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := b.InvokeTurn(ctx, cwd, spi.AgentInvocationInvokeTurnParams{Prompt: "wait", ReadOnly: true, TimeoutMs: 500})
	if result.OK || err == nil || toProviderError(err).Code != spi.ErrTimeout || ctx.Err() != nil {
		t.Fatalf("deadline not enforced: %+v %v", result, err)
	}
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("native turn outlived the caller deadline")
	}
}

func TestSPISharedPromptBoundedFanout(t *testing.T) {
	var active, arrived atomic.Int32
	var exceeded atomic.Bool
	pair := make(chan struct{})
	b, cwd := invocationFixture(t, func(ctx context.Context, s sessions.Spec, prompt string) (sessions.Completion, error) {
		if active.Add(1) > 2 {
			exceeded.Store(true)
		}
		defer active.Add(-1)
		if arrived.Add(1) == 2 {
			close(pair)
		}
		select {
		case <-pair:
		case <-ctx.Done():
			return sessions.Completion{}, ctx.Err()
		}
		if s.Target.Kind == "claude" {
			return sessions.Completion{}, errors.New("fixture failure")
		}
		return sessions.Completion{Final: s.Target.Kind + " " + prompt}, nil
	})
	params := spi.AgentInvocationFanoutParams{Targets: []string{"codex", "claude", "gemini-neon"}, Prompt: "shared", ReadOnly: true, MaxConcurrency: 2, TimeoutMs: 3000}
	result, err := b.Fanout(context.Background(), cwd, params)
	if err != nil || exceeded.Load() || result.Succeeded != 2 || result.Failed != 1 || len(result.Results) != 3 {
		t.Fatalf("incorrect partial fanout: %+v %v", result, err)
	}
	for i, want := range []string{"codex shared", "", "antigravity shared"} {
		child := result.Results[i]
		if child.Target != params.Targets[i] || child.OK != (want != "") || child.Output != want || (child.OK && child.SessionID == "") || (!child.OK && child.Error == "") {
			t.Fatalf("incorrect child %d: %+v", i, child)
		}
	}
}

func TestSPIWireDeadlineIncludesPreparation(t *testing.T) {
	var prepared bool
	b := &routerInvocationBackend{prepare: func(ctx context.Context, _ string) (spi.AgentInvocationListTargetsResult, sessionCall, error) {
		prepared = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 100*time.Millisecond {
			t.Fatal("wire deadline missing during preparation")
		}
		<-ctx.Done()
		return spi.AgentInvocationListTargetsResult{}, nil, ctx.Err()
	}}
	p := InvocationProvider{Backend: b, Cwd: invocationDir(t)}
	reply := p.handleLine(context.Background(), []byte(`{"spi":"0.2","id":"deadline","contract":"agent-invocation@0.1","op":"invoke-turn","context":{"deadlineMs":100},"params":{"prompt":"sample","readOnly":true,"timeoutMs":5000}}`))
	if !prepared || reply.OK || reply.Error == nil || reply.Error.Code != spi.ErrTimeout {
		t.Fatalf("unexpected deadline response: %+v", reply)
	}
}

func TestSPIEmptyNativeOutputFails(t *testing.T) {
	b, cwd := invocationFixture(t, func(context.Context, sessions.Spec, string) (sessions.Completion, error) {
		return sessions.Completion{Final: "   "}, nil
	})
	result, err := b.InvokeTurn(context.Background(), cwd, spi.AgentInvocationInvokeTurnParams{Prompt: "sample", ReadOnly: true, TimeoutMs: 3000})
	if err == nil && result.OK {
		t.Fatalf("empty output counted as completed: %+v", result)
	}
}

func TestSPIRejectsRemappedHarness(t *testing.T) {
	b := &routerInvocationBackend{prepare: func(context.Context, string) (spi.AgentInvocationListTargetsResult, sessionCall, error) {
		listed := spi.AgentInvocationListTargetsResult{Targets: []spi.AgentTargetInfo{
			{ID: "codex", Harness: "claude", Status: "ready"},
			{ID: "claude", Harness: "codex", Status: "ready"},
			{ID: "gemini-neon", Harness: "claude", Status: "ready"},
		}}
		return listed, func(context.Context, sessions.Request) (sessions.Response, error) {
			t.Error("remapped target reached session service")
			return sessions.Response{}, sessions.ErrUnavailable
		}, nil
	}}
	cwd := invocationDir(t)
	for _, target := range []string{"codex", "claude-code", "antigravity"} {
		result, err := b.InvokeTurn(context.Background(), cwd, spi.AgentInvocationInvokeTurnParams{Target: &target, Prompt: "sample", ReadOnly: true})
		if err == nil || result.OK {
			t.Fatalf("remapped %s accepted: %+v", target, result)
		}
	}
}

func TestSPIRejectsConflictingFanoutTargets(t *testing.T) {
	b, cwd := invocationFixture(t, func(context.Context, sessions.Spec, string) (sessions.Completion, error) {
		t.Error("invalid fanout reached native driver")
		return sessions.Completion{}, sessions.ErrUnavailable
	})
	for _, targets := range [][]string{
		{"claude", "claude-code"},
		{"antigravity", "gemini-neon"},
		{"default", "codex"},
		{"codex", "two", "three", "four", "five", "six", "seven", "eight", "nine"},
	} {
		result, err := b.Fanout(context.Background(), cwd, spi.AgentInvocationFanoutParams{Targets: targets, Prompt: "shared", ReadOnly: true})
		if err == nil || result.Succeeded != 0 {
			t.Fatalf("invalid fanout accepted: %v %+v", targets, result)
		}
	}
}

func TestSPIConcurrentInvocations(t *testing.T) {
	inputs := []struct{ target, prompt, want string }{
		{"claude", "apple", "claude apple"},
		{"codex", "pear", "codex pear"},
		{"gemini-neon", "plum", "antigravity plum"},
	}
	var arrived atomic.Int32
	allStarted := make(chan struct{})
	b, cwd := invocationFixture(t, func(ctx context.Context, s sessions.Spec, prompt string) (sessions.Completion, error) {
		if int(arrived.Add(1)) == len(inputs) {
			close(allStarted)
		}
		select {
		case <-allStarted:
			return sessions.Completion{Final: s.Target.Kind + " " + prompt}, nil
		case <-ctx.Done():
			return sessions.Completion{}, ctx.Err()
		}
	})
	type outcome struct {
		index  int
		result spi.AgentInvocationInvokeTurnResult
		err    error
	}
	completed := make(chan outcome, len(inputs))
	for index, input := range inputs {
		go func() {
			result, err := b.InvokeTurn(context.Background(), cwd, spi.AgentInvocationInvokeTurnParams{Target: &input.target, ReadOnly: true, Prompt: input.prompt, TimeoutMs: 3000})
			completed <- outcome{index, result, err}
		}()
	}
	seen := map[string]bool{}
	for range inputs {
		done := <-completed
		input, result := inputs[done.index], done.result
		if done.err != nil || !result.OK || result.Target != input.target || result.Output != input.want || result.SessionID == "" || seen[result.SessionID] {
			t.Errorf("unexpected concurrent result for %s: %+v %v", input.target, result, done.err)
		}
		seen[result.SessionID] = true
	}
}
