package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ryanhelms/harness-router/internal/harnesses"
	"github.com/ryanhelms/harness-router/internal/service"
	"github.com/ryanhelms/harness-router/internal/spi"
)

type mockInvocationBackend struct {
	targets  []spi.AgentTargetInfo
	sessions []spi.AgentInvocationSessionInfo
}

func (m *mockInvocationBackend) ListTargets(_ context.Context, _ string, params spi.AgentInvocationListTargetsParams) (spi.AgentInvocationListTargetsResult, error) {
	out := make([]spi.AgentTargetInfo, 0, len(m.targets))
	var def *string
	for _, tgt := range m.targets {
		if params.Harness != nil && *params.Harness != "" && tgt.Harness != *params.Harness {
			continue
		}
		if !params.IncludeUnavailable && tgt.Status == "unavailable" {
			continue
		}
		if def == nil && tgt.Status == "ready" {
			id := tgt.ID
			def = &id
		}
		out = append(out, tgt)
	}
	return spi.AgentInvocationListTargetsResult{Targets: out, DefaultTarget: def}, nil
}

func (m *mockInvocationBackend) InvokeTurn(_ context.Context, _ string, params spi.AgentInvocationInvokeTurnParams) (spi.AgentInvocationInvokeTurnResult, error) {
	target := "codex"
	if params.Target != nil && *params.Target != "" {
		target = *params.Target
	}
	return spi.AgentInvocationInvokeTurnResult{
		OK:        true,
		Target:    target,
		Output:    "echo:" + params.Prompt,
		SessionID: "ses_mock123",
	}, nil
}

func (m *mockInvocationBackend) Fanout(_ context.Context, _ string, params spi.AgentInvocationFanoutParams) (spi.AgentInvocationFanoutResult, error) {
	results := make([]spi.AgentInvocationFanoutChildResult, 0, len(params.Targets))
	for _, tgt := range params.Targets {
		results = append(results, spi.AgentInvocationFanoutChildResult{
			Target:    tgt,
			OK:        true,
			SessionID: "ses_" + tgt,
			Output:    tgt + ":" + params.Prompt,
		})
	}
	return spi.AgentInvocationFanoutResult{
		Results:   results,
		Succeeded: len(results),
		Failed:    0,
	}, nil
}

func (m *mockInvocationBackend) ListSessions(_ context.Context, _ string, _ spi.AgentInvocationListSessionsParams) (spi.AgentInvocationListSessionsResult, error) {
	return spi.AgentInvocationListSessionsResult{Sessions: m.sessions}, nil
}

func TestAgentInvocationProviderStdioProtocol(t *testing.T) {
	p := &InvocationProvider{
		Home: t.TempDir(),
		Cwd:  t.TempDir(),
		Backend: &mockInvocationBackend{
			targets: []spi.AgentTargetInfo{
				{ID: "codex", Harness: "codex", Status: "ready", Name: "codex"},
				{ID: "pi", Harness: "pi", Status: "unavailable", Name: "pi"},
			},
			sessions: []spi.AgentInvocationSessionInfo{
				{SessionID: "ses_1", Target: "codex", Harness: "codex", Status: "idle"},
			},
		},
	}

	requests := []string{
		`{"spi":"0.2","id":"r1","contract":"agent-invocation@0.1","op":"spi.ping","params":{}}`,
		`{"spi":"0.2","id":"r2","contract":"agent-invocation@0.1","op":"list-targets","params":{}}`,
		`{"spi":"0.2","id":"r3","contract":"agent-invocation@0.1","op":"invoke-turn","params":{"prompt":"hello"}}`,
		`{"spi":"0.2","id":"r4","contract":"agent-invocation@0.1","op":"fanout","params":{"targets":["codex","claude"],"prompt":"check"}}`,
		`{"spi":"0.2","id":"r5","contract":"agent-invocation@0.1","op":"list-sessions","params":{}}`,
		`{"spi":"0.2","id":"r6","contract":"agent-invocation@0.1","op":"invoke-turn","params":{}}`,
		`{"spi":"0.2","id":"r7","contract":"agent-invocation@0.1","op":"__tck_nonexistent_op__","params":{}}`,
	}

	var out bytes.Buffer
	err := p.ServeStdio(context.Background(), strings.NewReader(strings.Join(requests, "\n")+"\n"), &out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(requests) {
		t.Fatalf("expected %d responses, got %d: %s", len(requests), len(lines), out.String())
	}

	decodeEnv := func(line string) spi.WireResponseEnvelope[json.RawMessage] {
		var env spi.WireResponseEnvelope[json.RawMessage]
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("invalid wire response %q: %v", line, err)
		}
		return env
	}

	if r1 := decodeEnv(lines[0]); !r1.OK || r1.SPI != spi.Version || r1.Provider != "harness-router" {
		t.Fatalf("unexpected spi.ping response: %+v", r1)
	}
	r2 := decodeEnv(lines[1])
	var lt spi.AgentInvocationListTargetsResult
	if !r2.OK || json.Unmarshal(*r2.Result, &lt) != nil || len(lt.Targets) != 1 || lt.Targets[0].ID != "codex" {
		t.Fatalf("unexpected list-targets response: %s", lines[1])
	}
	r3 := decodeEnv(lines[2])
	var it spi.AgentInvocationInvokeTurnResult
	if !r3.OK || json.Unmarshal(*r3.Result, &it) != nil || !it.OK || it.Output != "echo:hello" {
		t.Fatalf("unexpected invoke-turn response: %s", lines[2])
	}
	r4 := decodeEnv(lines[3])
	var fo spi.AgentInvocationFanoutResult
	if !r4.OK || json.Unmarshal(*r4.Result, &fo) != nil || fo.Succeeded != 2 || len(fo.Results) != 2 {
		t.Fatalf("unexpected fanout response: %s", lines[3])
	}
	r5 := decodeEnv(lines[4])
	var ls spi.AgentInvocationListSessionsResult
	if !r5.OK || json.Unmarshal(*r5.Result, &ls) != nil || len(ls.Sessions) != 1 || ls.Sessions[0].SessionID != "ses_1" {
		t.Fatalf("unexpected list-sessions response: %s", lines[4])
	}
	if r6 := decodeEnv(lines[5]); r6.OK || r6.Error == nil || r6.Error.Code != spi.ErrInvalidParams {
		t.Fatalf("expected INVALID_PARAMS for empty prompt, got %s", lines[5])
	}
	if r7 := decodeEnv(lines[6]); r7.OK || r7.Error == nil || r7.Error.Code != spi.ErrUnsupportedOp {
		t.Fatalf("expected UNSUPPORTED_OP for unknown op, got %s", lines[6])
	}
}

func TestRegisterSPIProvidersIsolationAndSuccess(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fakeHome := filepath.Join(dir, "home")
	routerHome := filepath.Join(dir, "router")

	env := map[string]string{
		"HOME":                fakeHome,
		"HARNESS_ROUTER_HOME": routerHome,
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}

	results, err := RegisterSPIProviders("/usr/local/bin/harness-router", "0.2.0", spi.RegisterOptions{EnvLookup: lookup})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || !results[0].Skipped || !results[1].Skipped {
		t.Fatalf("expected both registrations to skip without HARNESS_SPI_HOME, got %+v", results)
	}
	if _, statErr := os.Stat(filepath.Join(fakeHome, ".config", "harness-spi")); !os.IsNotExist(statErr) {
		t.Fatal("clobbered HOME/.config/harness-spi during isolated HARNESS_ROUTER_HOME run")
	}

	spiHome := filepath.Join(dir, "spi")
	env["HARNESS_SPI_HOME"] = spiHome
	results, err = RegisterSPIProviders("/usr/local/bin/harness-router", "0.2.0", spi.RegisterOptions{EnvLookup: lookup})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Skipped || results[1].Skipped {
		t.Fatalf("expected both registrations to succeed inside HARNESS_SPI_HOME, got %+v", results)
	}
	for _, r := range results {
		if err := spi.CheckDescriptorPermissions(r.File); err != nil {
			t.Fatalf("descriptor %s failed permission check: %v", r.File, err)
		}
	}
}

func TestRouterInvocationBackendReadOnlyAndAccessProfileCompat(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "router-home")
	spiHome := filepath.Join(dir, "spi-empty")
	t.Setenv("HARNESS_SPI_HOME", spiHome)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)

	// Explicit missing paths also exclude system-wide native installations.
	type registryFixture struct {
		Global map[string]harnesses.Profile `json:"global"`
	}
	profiles := registryFixture{Global: map[string]harnesses.Profile{
		"claude":      {Kind: "claude", Access: "unrestricted"},
		"codex":       {Kind: "codex", Access: "unrestricted"},
		"gemini-neon": {Kind: "antigravity", Model: "fixture"},
		"pi":          {Kind: "pi"}, "copilot": {Kind: "copilot"},
	}}
	for name, profile := range profiles.Global {
		profile.Executable = filepath.Join(dir, "absent")
		profiles.Global[name] = profile
	}
	data, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "harness-profiles.json"), data, 0600); err != nil {
		t.Fatal(err)
	}

	backend := &routerInvocationBackend{home: home}
	ctx := context.Background()
	listed, err := backend.ListTargets(ctx, dir, spi.AgentInvocationListTargetsParams{IncludeUnavailable: true})
	if err != nil {
		t.Fatalf("expected harness-profiles.json with access field to load cleanly, got %v", err)
	}
	if len(listed.Targets) == 0 {
		t.Fatal("expected targets to be listed")
	}

	if listed.DefaultTarget != nil {
		t.Fatal("unconfigured default")
	}
	for _, target := range listed.Targets {
		if target.Status == "ready" {
			t.Fatal(target)
		}
	}
	for _, ro := range []bool{false, true} {
		turn, err := backend.InvokeTurn(ctx, dir, spi.AgentInvocationInvokeTurnParams{Prompt: "orchard", ReadOnly: ro})
		if err == nil || turn.OK {
			t.Fatal("unconfigured turn succeeded")
		}
		fan, err := backend.Fanout(ctx, dir, spi.AgentInvocationFanoutParams{Targets: []string{"default"}, Prompt: "orchard", ReadOnly: ro})
		if err == nil || fan.Succeeded != 0 {
			t.Fatal("unconfigured fanout succeeded")
		}
	}
	if err := os.WriteFile(filepath.Join(home, "harness-profiles.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.ListTargets(ctx, dir, spi.AgentInvocationListTargetsParams{}); err == nil {
		t.Fatal("ignored invalid registry")
	}
}

func TestRejectAmbiguousSPIExecution(t *testing.T) {
	p := InvocationProvider{Backend: &mockInvocationBackend{}}
	for _, line := range []string{
		`{"op":"fanout","params":{"targets":["codex"],"prompt":"x","prompts":["y"]}}`,
		`{"op":"invoke-turn","params":{"prompt":"x","dryRun":true}}`,
		`{"spi":"9.0","op":"invoke-turn","params":{"prompt":"x"}}`,
	} {
		if got := p.handleLine(context.Background(), []byte(line)); got.OK || got.Error == nil {
			t.Fatalf("accepted incompatible request %s", line)
		}
	}
}

func TestInvocationDaemonReadiness(t *testing.T) {
	if !invocationDaemonAvailable(service.Runtime{}, syscall.ECONNREFUSED) || !invocationDaemonAvailable(service.Runtime{Version: version}, nil) {
		t.Fatal("cannot start or reuse daemon")
	}
	if invocationDaemonAvailable(service.Runtime{}, syscall.EACCES) || invocationDaemonAvailable(service.Runtime{Version: "old"}, nil) {
		t.Fatal("incompatible daemon reported ready")
	}
}
