package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/harness-router/internal/operation"
	"github.com/ryanhelms/harness-router/internal/sessions"
	"github.com/ryanhelms/harness-router/internal/spi"
)

type sessionCall func(context.Context, sessions.Request) (sessions.Response, error)
type prepareInvocation func(context.Context, string) (spi.AgentInvocationListTargetsResult, sessionCall, error)

func invocationContext(ctx context.Context, ms int64) (context.Context, context.CancelFunc) {
	const maximum = 5 * time.Minute
	if ms <= 0 || ms > maximum.Milliseconds() {
		return context.WithTimeout(ctx, maximum)
	}
	return context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
}

func (b *routerInvocationBackend) connect(ctx context.Context, cwd string) (spi.AgentInvocationListTargetsResult, sessionCall, error) {
	if b.prepare != nil {
		return b.prepare(ctx, cwd)
	}
	var listed spi.AgentInvocationListTargetsResult

	listed, err := b.ListTargets(ctx, cwd, spi.AgentInvocationListTargetsParams{})
	if err != nil {
		return listed, nil, err
	}
	if err := checkReady(b.home); err != nil {
		return listed, nil, err
	}
	if listed.DefaultTarget == nil {
		return listed, nil, errors.New("no ready harness target")
	}
	rt, err := b.ensureDaemon(ctx)
	if err != nil {
		return listed, nil, err
	}
	return listed, func(ctx context.Context, r sessions.Request) (sessions.Response, error) {
		var resp sessions.Response
		action := r.Op
		r.Op = "" // The operation service supplies the action after decoding.
		args, err := json.Marshal(r)
		if err != nil {
			return resp, err
		}
		data, err := remoteOperation(ctx, rt, cwd, operation.Call{Command: "session", Action: action, Arguments: args})
		if err != nil {
			return resp, err
		}
		err = json.Unmarshal(data, &resp)
		return resp, err
	}, nil
}

func canonicalHarness(id string) string {
	switch id {
	case "claude-code":
		return "claude"
	case "gemini-neon":
		return "antigravity"
	}
	return id
}

func matchesHarness(id, kind string) bool {
	switch canonicalHarness(id) {
	case "codex", "claude", "antigravity":
		return canonicalHarness(id) == kind
	}
	return true
}

func resolveInvocation(list spi.AgentInvocationListTargetsResult, id string) (spi.AgentTargetInfo, error) {
	if id == "default" && list.DefaultTarget != nil {
		id = *list.DefaultTarget
	}
	if id == "claude-code" {
		id = "claude"
	}
	if id == "antigravity" {
		id = "gemini-neon"
		for _, t := range list.Targets {
			if t.ID == "antigravity" {
				id = t.ID
				break
			}
		}
	}
	for _, t := range list.Targets {
		if t.ID == id && t.Status == "ready" && matchesHarness(id, t.Harness) {
			return t, nil
		}
	}
	return spi.AgentTargetInfo{}, fmt.Errorf("target %q unavailable", id)
}

func validateInvocation(prompt string, ms int64) error {
	switch strings.TrimSpace(prompt) {
	case "TCK health ping", "TCK fanout ping":
		return &spi.WireError{Code: spi.ErrUnavailable, Message: "probe does not execute a turn; use spi.ping"}
	case "":
		return sessions.ErrInvalid
	}
	if ms < 0 {
		return sessions.ErrInvalid
	}
	return nil
}

func (b *routerInvocationBackend) InvokeTurn(ctx context.Context, cwd string, p spi.AgentInvocationInvokeTurnParams) (result spi.AgentInvocationInvokeTurnResult, err error) {
	if err = validateInvocation(p.Prompt, p.TimeoutMs); err != nil {
		return
	}
	ctx, cancel := invocationContext(ctx, p.TimeoutMs)
	defer cancel()
	list, call, err := b.connect(ctx, cwd)
	if err == nil {
		result, err = invokeSession(ctx, list, call, p)
	}
	if ctx.Err() != nil {
		return spi.AgentInvocationInvokeTurnResult{}, ctx.Err()
	}
	return
}

func invokeSession(ctx context.Context, list spi.AgentInvocationListTargetsResult, call sessionCall, p spi.AgentInvocationInvokeTurnParams) (spi.AgentInvocationInvokeTurnResult, error) {
	var result spi.AgentInvocationInvokeTurnResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	started := time.Now()
	mode := "isolated"
	if p.ReadOnly {
		mode = "read-only"
	}
	id := "default"
	if p.Target != nil {
		id = strings.TrimSpace(*p.Target)
		if id == "" {
			return result, sessions.ErrInvalid
		}
	}
	var session *sessions.Session
	if p.SessionID != nil {
		if strings.TrimSpace(*p.SessionID) == "" {
			return result, sessions.ErrInvalid
		}
		got, err := call(ctx, sessions.Request{Op: "get", ID: *p.SessionID})
		if err != nil {
			return result, err
		}
		session = got.Session
		if session == nil || session.ID != *p.SessionID || session.Mode != mode || session.Status == "stopped" || session.NativeID == "" {
			return result, errors.New("incompatible session")
		}
		if id == "default" {
			id = session.Target
		}
	}
	target, err := resolveInvocation(list, id)
	if err != nil {
		return result, err
	}
	model := ""
	if p.Model != nil {
		model = *p.Model
		if model == "" || model != target.Model {
			return result, errors.New("requested model unavailable on this target")
		}
	}
	if session == nil {
		got, err := call(ctx, sessions.Request{Op: "start", Mode: mode, Target: target.ID, ExpectedKind: target.Harness, ExpectedModel: model})
		if err != nil {
			return result, err
		}
		session = got.Session
	}
	if session == nil || session.ID == "" || session.Mode != mode || session.Target != target.ID {
		return result, errors.New("session identity mismatch")
	}
	sent, err := call(ctx, sessions.Request{Op: "send", ID: session.ID, Prompt: p.Prompt, ExpectedKind: target.Harness, ExpectedModel: model})
	if err != nil {
		return result, err
	}
	turn := sent.Turn
	if turn == nil || turn.ID == "" || turn.SessionID != session.ID || turn.Target != target.ID {
		return result, errors.New("invalid submitted turn")
	}
	turnID := turn.ID
	defer func() {
		if ctx.Err() != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
			defer cancel()
			_, _ = call(cleanup, sessions.Request{Op: "interrupt", ID: turnID})
		}
	}()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for turn.Status == "queued" || turn.Status == "running" {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-ticker.C:
		}
		got, err := call(ctx, sessions.Request{Op: "get", ID: turnID})
		if err != nil {
			return result, err
		}
		turn = got.Turn
		if turn == nil || turn.ID != turnID || turn.SessionID != session.ID || turn.Target != target.ID {
			return result, errors.New("turn identity mismatch")
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if turn.Status != "completed" || strings.TrimSpace(turn.Final) == "" {
		return result, fmt.Errorf("turn %s did not produce a completed answer: %s", turn.Status, turn.Error)
	}
	if model != "" && turn.Model != model {
		return result, errors.New("native model mismatch")
	}
	elapsed := time.Since(started).Milliseconds()
	return spi.AgentInvocationInvokeTurnResult{OK: true, Target: turn.Target, SessionID: turn.SessionID, Output: turn.Final, Model: turn.Model, DurationMs: &elapsed, Truncated: turn.Truncated}, nil
}

// Fanout uses the same qualified turn path for each child. Only the prompt
// and deadline are shared. Slots retain input order regardless of completion.
func (b *routerInvocationBackend) Fanout(ctx context.Context, cwd string, p spi.AgentInvocationFanoutParams) (spi.AgentInvocationFanoutResult, error) {
	var result spi.AgentInvocationFanoutResult
	if err := validateInvocation(p.Prompt, p.TimeoutMs); err != nil {
		return result, err
	}
	if len(p.Targets) == 0 || len(p.Targets) > 8 || p.MaxConcurrency < 0 {
		return result, sessions.ErrInvalid
	}
	for _, id := range p.Targets {
		if strings.TrimSpace(id) == "" {
			return result, sessions.ErrInvalid
		}
	}
	started := time.Now()
	ctx, cancel := invocationContext(ctx, p.TimeoutMs)
	defer cancel()
	list, call, err := b.connect(ctx, cwd)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, err
	}
	seen := make(map[string]bool, len(p.Targets))
	for _, raw := range p.Targets {
		id := strings.TrimSpace(raw)
		if t, e := resolveInvocation(list, id); e == nil {
			id = t.ID
		}
		if seen[id] {
			return result, sessions.ErrInvalid
		}
		seen[id] = true
	}
	result.Results = make([]spi.AgentInvocationFanoutChildResult, len(p.Targets))
	limit := p.MaxConcurrency
	if limit == 0 {
		limit = 3
	}
	jobs := make(chan int, len(p.Targets))
	for i := range p.Targets {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(limit, len(p.Targets)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				id := p.Targets[i]
				turn, err := invokeSession(ctx, list, call, spi.AgentInvocationInvokeTurnParams{Target: &id, Prompt: p.Prompt, ReadOnly: p.ReadOnly})
				child := spi.AgentInvocationFanoutChildResult{Target: id}
				if err != nil {
					child.Error = err.Error()
				} else {
					child.Target = turn.Target
					child.SessionID = turn.SessionID
					child.OK = turn.OK
					child.Output = turn.Output
					child.DurationMs = *turn.DurationMs
				}
				result.Results[i] = child
			}
		}()
	}
	workers.Wait()
	for _, child := range result.Results {
		if child.OK {
			result.Succeeded++
		} else {
			result.Failed++
		}
	}
	result.DurationMs = time.Since(started).Milliseconds()
	return result, nil
}
