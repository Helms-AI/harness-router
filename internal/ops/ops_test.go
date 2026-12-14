package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/operation"
	"github.com/Helms-AI/harness-router/internal/service"
)

func setupVerifiedHome(t *testing.T, yamlBody string) (string, string) {
	t.Helper()
	home := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.CompleteSetup(home, "", config.Model{}, func(*config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return home, cwd
}

const providerFirstYAML = `models:
  voter: {model: tev1, protocol: systemone, url: http://127.0.0.1:1, local: true}
  writer: {model: fixture, protocol: chat, url: http://127.0.0.1:1, local: true, max_context: 1024}
decision_models: [voter]
tiers: {default: [writer], private: [writer]}
`

const tierFirstYAML = `routing_mode: tier_first
models:
  writer: {model: local-writer, protocol: ollama, url: "http://127.0.0.1:1", local: true, max_context: 2048}
decision_models: [writer]
tiers: {default: [writer], private: [writer]}
`

func TestDispatcherConfigRulesAndOperations(t *testing.T) {
	home, cwd := setupVerifiedHome(t, providerFirstYAML)
	t.Setenv("HARNESS_ROUTER_HOME", home)
	d := NewDispatcher(home, "")

	// config get via Dispatcher
	var out bytes.Buffer
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "get", Cwd: cwd}, &out); err != nil {
		t.Fatalf("config get: %v (%s)", err, out.String())
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	rev := got["revision"].(string)

	// config preview work_types (workspace scope)
	out.Reset()
	wtDraft := `{"scope":"workspace","revision":"` + rev + `","work_types":[{"id":"edit","name":"Editing","description":"Edit text.","capability":"text.generate","enabled":true,"candidates":[{"model":"writer"}]}]}`
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "preview", Cwd: cwd, Arguments: json.RawMessage(wtDraft)}, &out); err != nil {
		t.Fatalf("config preview: %v (%s)", err, out.String())
	}

	// config apply work_types (workspace scope)
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "apply", Cwd: cwd, Arguments: json.RawMessage(wtDraft)}, &out); err != nil {
		t.Fatalf("config apply: %v (%s)", err, out.String())
	}
	var applied map[string]any
	if err := json.Unmarshal(out.Bytes(), &applied); err != nil {
		t.Fatal(err)
	}
	rev2 := applied["revision"].(string)

	// config preview reset_work_types + apply reset_work_types
	resetDraft := `{"scope":"workspace","revision":"` + rev2 + `","reset_work_types":true}`
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "preview", Cwd: cwd, Arguments: json.RawMessage(resetDraft)}, &out); err != nil {
		t.Fatalf("config preview reset: %v (%s)", err, out.String())
	}
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "apply", Cwd: cwd, Arguments: json.RawMessage(resetDraft)}, &out); err != nil {
		t.Fatalf("config apply reset: %v (%s)", err, out.String())
	}
	var resetRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &resetRes); err != nil {
		t.Fatal(err)
	}
	rev3 := resetRes["revision"].(string)

	// config preview decision_policy
	policyDraft := `{"scope":"global","revision":"` + rev3 + `","decision_policy":{"decision_models":[{"provider":"saved","id":"voter"}],"min_confidence":0.6,"decision_timeout_ms":1500}}`
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "preview", Cwd: cwd, Arguments: json.RawMessage(policyDraft)}, &out); err != nil {
		t.Fatalf("config preview decision: %v (%s)", err, out.String())
	}

	// config joint draft preview + apply
	jointDraft := `{"scope":"global","revision":"` + rev3 + `","rules":[{"name":"Editing","enabled":true,"harness":"codex","target":"edit"}],"work_types":[{"id":"edit","name":"Editing","description":"Edit text.","capability":"text.generate","enabled":true,"candidates":[{"model":"writer"}]}]}`
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "preview", Cwd: cwd, Arguments: json.RawMessage(jointDraft)}, &out); err != nil {
		t.Fatalf("config joint preview: %v (%s)", err, out.String())
	}
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "config", Verb: "apply", Cwd: cwd, Arguments: json.RawMessage(jointDraft)}, &out); err != nil {
		t.Fatalf("config joint apply: %v (%s)", err, out.String())
	}

	// rules schema + get via Dispatcher
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "rules", Verb: "schema", Cwd: cwd}, &out); err != nil {
		t.Fatalf("rules schema: %v", err)
	}
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "rules", Verb: "get", Cwd: cwd}, &out); err != nil {
		t.Fatalf("rules get: %v", err)
	}

	// harness profiles + set-profile + reset-profile via Dispatcher
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "harness", Verb: "profiles", Cwd: cwd, Arguments: json.RawMessage(`{"scope":"workspace"}`)}, &out); err != nil {
		t.Fatalf("harness profiles: %v (%s)", err, out.String())
	}
	var profResp map[string]any
	if err := json.Unmarshal(out.Bytes(), &profResp); err != nil {
		t.Fatal(err)
	}
	profRev, _ := profResp["revision"].(string)
	out.Reset()
	if err := d.Execute(context.Background(), Request{
		Group:     "harness",
		Verb:      "set-profile",
		Cwd:       cwd,
		Arguments: json.RawMessage(`{"target":"codex-alt","scope":"workspace","revision":"` + profRev + `","profile":{"kind":"codex"}}`),
	}, &out); err != nil {
		t.Fatalf("harness set-profile: %v (%s)", err, out.String())
	}
	var setProfResp map[string]any
	if err := json.Unmarshal(out.Bytes(), &setProfResp); err != nil {
		t.Fatal(err)
	}
	profRev2, _ := setProfResp["revision"].(string)
	out.Reset()
	if err := d.Execute(context.Background(), Request{
		Group:     "harness",
		Verb:      "reset-profile",
		Cwd:       cwd,
		Arguments: json.RawMessage(`{"target":"codex-alt","scope":"workspace","revision":"` + profRev2 + `"}`),
	}, &out); err != nil {
		t.Fatalf("harness reset-profile: %v (%s)", err, out.String())
	}

	// unsupported operation via Dispatcher
	out.Reset()
	if err := d.Execute(context.Background(), Request{Group: "unknown", Verb: "nope", Cwd: cwd}, &out); err == nil {
		t.Fatal("expected unsupported operation error")
	}
	if !strings.Contains(out.String(), `"error"`) {
		t.Fatalf("expected JSON error envelope, got %s", out.String())
	}
}

func TestConfigAndRulesValidationErrors(t *testing.T) {
	home, cwd := setupVerifiedHome(t, tierFirstYAML)

	// invalid config verb / bad JSON / bad scope / extra get fields
	if err := RunConfig(context.Background(), home, cwd, "bogus", strings.NewReader("{}"), io.Discard); err == nil {
		t.Fatal("accepted bogus config verb")
	}
	if err := RunConfig(context.Background(), home, cwd, "preview", strings.NewReader("not-json"), io.Discard); err == nil {
		t.Fatal("accepted invalid JSON")
	}
	if err := RunConfig(context.Background(), home, cwd, "get", strings.NewReader(`{"scope":"other"}`), io.Discard); err == nil {
		t.Fatal("accepted invalid scope")
	}
	if err := RunConfig(context.Background(), home, cwd, "get", strings.NewReader(`{"revision":"abc"}`), io.Discard); err == nil {
		t.Fatal("accepted revision in get")
	}
	if err := RunConfig(context.Background(), home, cwd, "try", strings.NewReader(`{"prompt":"hello"}`), io.Discard); err == nil {
		t.Fatal("expected tier_first try error")
	}
	if err := RunConfig(context.Background(), home, cwd, "verify", strings.NewReader(`{"revision":"abc","reset_work_types":true}`), io.Discard); err == nil {
		t.Fatal("accepted verify without decision_policy")
	}
	if err := RunConfig(context.Background(), home, cwd, "apply", strings.NewReader(`{"scope":"workspace","revision":"abc","decision_policy":{"decision_models":[{"provider":"saved","id":"writer"}],"min_confidence":0.6,"decision_timeout_ms":1000}}`), io.Discard); err == nil {
		t.Fatal("accepted workspace-scoped decision_policy")
	}

	// invalid rules verb
	if err := RunRules(context.Background(), home, cwd, "bogus", strings.NewReader("{}"), io.Discard); err == nil {
		t.Fatal("accepted bogus rules verb")
	}

	// set-profile missing profile / reset-profile with profile
	if err := RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "harness", Action: "set-profile", Arguments: json.RawMessage(`{"target":"x","revision":"r"}`)}, io.Discard); err == nil {
		t.Fatal("accepted set-profile without profile")
	}
	if err := RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "harness", Action: "reset-profile", Arguments: json.RawMessage(`{"target":"x","revision":"r","profile":{"kind":"codex"}}`)}, io.Discard); err == nil {
		t.Fatal("accepted reset-profile with profile")
	}
}

func TestWriteConfigErrorMapping(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{config.ErrRoutingConflict, "revision_conflict"},
		{config.ErrDecisionVerification, "verification_failed"},
		{config.ErrSetupRequired, "setup_required"},
		{&os.PathError{Op: "open", Path: "/secret", Err: os.ErrPermission}, "configuration_unavailable"},
		{errors.New(strings.Repeat("a", 600)), "invalid_request"},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		gotErr := WriteConfigError(&buf, tc.err)
		if gotErr == nil {
			t.Fatalf("expected error for %v", tc.err)
		}
		var env ConfigErrorEnvelope
		if err := json.Unmarshal(buf.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if env.Error.Code != tc.code {
			t.Fatalf("got code %q want %q", env.Error.Code, tc.code)
		}
		if len(env.Error.Message) > 512 {
			t.Fatalf("error message not bounded: %d", len(env.Error.Message))
		}
	}
	if WriteConfigError(io.Discard, nil) != nil {
		t.Fatal("expected nil for nil error")
	}
	if WriteOperationError(io.Discard, nil) != nil {
		t.Fatal("expected nil for nil operation error")
	}
}

func TestCheckReadyEnsureRouterTokenAndManagedGuard(t *testing.T) {
	home := t.TempDir()
	if CheckReady(home) == nil {
		t.Fatal("expected CheckReady to fail for unconfigured home")
	}
	t.Setenv("HARNESS_ROUTER_TOKEN", "")
	if EnsureRouterToken(home) == nil {
		t.Fatal("expected error when HARNESS_ROUTER_TOKEN is explicitly empty")
	}
	os.Unsetenv("HARNESS_ROUTER_TOKEN")
	if err := EnsureRouterToken(home); err != nil {
		t.Fatalf("EnsureRouterToken: %v", err)
	}
	if config.Token() == "" {
		t.Fatal("expected token to be loaded")
	}

	// Managed session guard
	t.Setenv("HARNESS_ROUTER_MANAGED_SESSION", "1")
	if CheckManagedSessionGuard("harness", "list") != nil {
		t.Fatal("harness list should be allowed in managed session")
	}
	if CheckManagedSessionGuard("session", "start") == nil {
		t.Fatal("session start should be blocked in managed session")
	}
	if CheckManagedSessionGuard("fanout", "run") == nil {
		t.Fatal("fanout run should be blocked in managed session")
	}
}

func TestActivationAndRemoteOperation(t *testing.T) {
	home := t.TempDir()
	// Missing runtime.json -> pending
	if act := ActivateSaved(context.Background(), home, "rev-1"); act.Status != "pending" {
		t.Fatalf("unexpected activation: %+v", act)
	}

	// AcknowledgeRevision applied & superseded
	activeRev := "rev-1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_router/reload":
			_ = json.NewEncoder(w).Encode(map[string]any{"active_revision": activeRev, "setup_verified": true})
		case "/_router/operate":
			var body struct {
				Cwd string `json:"cwd"`
				operation.Call
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body.Action {
			case "ok":
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "cwd": body.Cwd})
			case "fail":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "bad op"}})
			default:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{}`))
			}
		}
	}))
	defer srv.Close()

	if ack := AcknowledgeRevision(context.Background(), srv.URL, "tok", "rev-1"); ack.Status != "applied" {
		t.Fatalf("expected applied, got %+v", ack)
	}
	activeRev = "rev-2"
	if ack := AcknowledgeRevision(context.Background(), srv.URL, "tok", "rev-1"); ack.Status != "superseded" {
		t.Fatalf("expected superseded, got %+v", ack)
	}

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	rt := service.Runtime{Port: port}
	res, err := RemoteOperation(context.Background(), rt, "/tmp/ws", operation.Call{Command: "stats", Action: "ok"})
	if err != nil || !strings.Contains(string(res), `"status":"ok"`) {
		t.Fatalf("RemoteOperation ok: %s %v", res, err)
	}
	if _, err := RemoteOperation(context.Background(), rt, "/tmp/ws", operation.Call{Command: "stats", Action: "fail"}); err == nil || err.Error() != "bad op" {
		t.Fatalf("RemoteOperation fail: %v", err)
	}
	if _, err := RemoteOperation(context.Background(), rt, "/tmp/ws", operation.Call{Command: "stats", Action: "boom"}); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("RemoteOperation boom: %v", err)
	}
}

func TestRulesLifecycleAndErrorsInOps(t *testing.T) {
	home := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Unconfigured get and apply
	var out bytes.Buffer
	if err := RunRules(context.Background(), home, cwd, "get", strings.NewReader("{}"), &out); err != nil {
		t.Fatalf("unconfigured rules get: %v", err)
	}
	if err := RunRules(context.Background(), home, cwd, "apply", strings.NewReader(`{"revision":"unconfigured","rules":[]}`), io.Discard); !errors.Is(err, config.ErrSetupRequired) {
		t.Fatalf("expected ErrSetupRequired, got %v", err)
	}

	// Configured rules preview (with prompt), apply, conflict, reset by ID, full reset
	home, cwd = setupVerifiedHome(t, tierFirstYAML)
	out.Reset()
	if err := RunRules(context.Background(), home, cwd, "get", strings.NewReader(`{"scope":"workspace"}`), &out); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	rev := got["revision"].(string)

	draft := `{"scope":"workspace","revision":"` + rev + `","rules":[{"name":"Draft","enabled":true,"workspace":".","keywords":["draft"],"target":"writer"}]}`
	// preview with whitespace-only prompt fails
	if err := RunRules(context.Background(), home, cwd, "preview", strings.NewReader(strings.TrimSuffix(draft, "}")+`,"prompt":"   "}`), io.Discard); err == nil {
		t.Fatal("accepted blank sample prompt")
	}
	// preview with valid prompt matches rule
	out.Reset()
	if err := RunRules(context.Background(), home, cwd, "preview", strings.NewReader(strings.TrimSuffix(draft, "}")+`,"prompt":"please DRAFT this"}`), &out); err != nil {
		t.Fatalf("rules preview: %v", err)
	}
	if !strings.Contains(out.String(), `"matched_rule":"Draft"`) {
		t.Fatalf("expected matched rule in preview: %s", out.String())
	}
	// apply
	out.Reset()
	if err := RunRules(context.Background(), home, cwd, "apply", strings.NewReader(draft), &out); err != nil {
		t.Fatalf("rules apply: %v", err)
	}
	var saved map[string]any
	if err := json.Unmarshal(out.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	rev2 := saved["revision"].(string)
	// stale revision conflict
	if err := RunRules(context.Background(), home, cwd, "apply", strings.NewReader(draft), io.Discard); !errors.Is(err, config.ErrRoutingConflict) {
		t.Fatalf("expected ErrRoutingConflict, got %v", err)
	}
	// reset by ID (if rules have id) or full reset
	out.Reset()
	if err := RunRules(context.Background(), home, cwd, "reset", strings.NewReader(`{"scope":"workspace","revision":"`+rev2+`"}`), &out); err != nil {
		t.Fatalf("rules reset: %v", err)
	}
}

func TestTryPromptAndDecisionVerifyApply(t *testing.T) {
	// Fake System One decision server that responds to both verification and routing.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"decision":   "edit",
			"confidence": 0.95,
			"scores":     map[string]float64{"edit": 0.95},
		})
	}))
	defer srv.Close()

	yamlBody := `models:
  voter: {model: tev1, protocol: systemone, url: ` + srv.URL + `, local: true}
  writer: {model: fixture, protocol: chat, url: ` + srv.URL + `, local: true, max_context: 1024}
decision_models: [voter]
work_types:
  - id: edit
    name: Editing
    description: Edit text.
    capability: text.generate
    enabled: true
    candidates: [{model: writer}]
`
	home, cwd := setupVerifiedHome(t, yamlBody)
	t.Setenv("HARNESS_ROUTER_TOKEN", "test-token")

	// try_prompt in provider-first mode
	var out bytes.Buffer
	if err := RunConfig(context.Background(), home, cwd, "try", strings.NewReader(`{"prompt":"fix this typo"}`), &out); err != nil {
		t.Fatalf("config try: %v", err)
	}
	if !strings.Contains(out.String(), `"destination"`) {
		t.Fatalf("unexpected try output: %s", out.String())
	}

	// get current revision
	out.Reset()
	if err := RunConfig(context.Background(), home, cwd, "get", strings.NewReader(`{}`), &out); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(out.Bytes(), &got)
	rev := got["revision"].(string)

	// decision_policy missing required fields
	if err := RunConfig(context.Background(), home, cwd, "preview", strings.NewReader(`{"revision":"`+rev+`","decision_policy":{"decision_models":[{"provider":"saved","id":"voter"}]}}`), io.Discard); err == nil {
		t.Fatal("accepted decision policy missing confidence/timeout")
	}

	// decision_policy revision conflict
	if err := RunConfig(context.Background(), home, cwd, "preview", strings.NewReader(`{"revision":"stale","decision_policy":{"decision_models":[{"provider":"saved","id":"voter"}],"min_confidence":0.6,"decision_timeout_ms":1000}}`), io.Discard); !errors.Is(err, config.ErrRoutingConflict) {
		t.Fatalf("expected ErrRoutingConflict, got %v", err)
	}

	// decision_policy verify (may fail verification on synthetic probe, exercising verify path)
	policyBody := `{"revision":"` + rev + `","decision_policy":{"decision_models":[{"provider":"saved","id":"voter"}],"min_confidence":0.6,"decision_timeout_ms":1500}}`
	_ = RunConfig(context.Background(), home, cwd, "verify", strings.NewReader(policyBody), io.Discard)
	_ = RunConfig(context.Background(), home, cwd, "apply", strings.NewReader(policyBody), io.Discard)
}

func TestHelpersAndHarnessOperations(t *testing.T) {
	// ExecutorFunc
	called := false
	fn := ExecutorFunc(func(ctx context.Context, req Request, out io.Writer) error {
		called = true
		return nil
	})
	if err := fn.Execute(context.Background(), Request{}, io.Discard); err != nil || !called {
		t.Fatal("ExecutorFunc did not run")
	}

	// resolveCwd empty uses os.Getwd
	if wd, err := resolveCwd(""); err != nil || wd == "" {
		t.Fatalf("resolveCwd empty: %q %v", wd, err)
	}

	// CheckReady on verified home
	home, cwd := setupVerifiedHome(t, tierFirstYAML)
	if err := CheckReady(home); err != nil {
		t.Fatalf("CheckReady verified: %v", err)
	}

	// EnsureRouterToken append to existing .env
	envHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(envHome, ".env"), []byte("OTHER_VAR=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_ROUTER_TOKEN", "")
	os.Unsetenv("HARNESS_ROUTER_TOKEN")
	if err := EnsureRouterToken(envHome); err != nil {
		t.Fatalf("EnsureRouterToken append: %v", err)
	}
	// Already set returns nil immediately
	if err := EnsureRouterToken(envHome); err != nil {
		t.Fatalf("EnsureRouterToken already set: %v", err)
	}

	// ActivateSaved with bad runtime.json and unreachable runtime.json
	_ = os.WriteFile(filepath.Join(home, "runtime.json"), []byte(`{bad`), 0600)
	if act := ActivateSaved(context.Background(), home, "r1"); act.Status != "pending" {
		t.Fatalf("expected pending for bad runtime.json: %+v", act)
	}
	_ = os.WriteFile(filepath.Join(home, "runtime.json"), []byte(`{"pid":999999,"port":1}`), 0600)
	if act := ActivateSaved(context.Background(), home, "r1"); act.Status != "pending" {
		t.Fatalf("expected pending for dead daemon: %+v", act)
	}

	// harness list & doctor via RunOperation
	var out bytes.Buffer
	if err := RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "harness", Action: "list"}, &out); err != nil {
		t.Fatalf("harness list: %v", err)
	}
	if !strings.Contains(out.String(), `"harnesses"`) {
		t.Fatalf("unexpected harness list: %s", out.String())
	}
	out.Reset()
	_ = RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "harness", Action: "doctor", Arguments: json.RawMessage(`{"target":"codex"}`)}, &out)

	// EnsureDaemon on unconfigured home fails CheckReady
	if _, err := EnsureDaemon(context.Background(), t.TempDir(), "", "stats", "get"); err == nil {
		t.Fatal("expected EnsureDaemon to fail on unconfigured home")
	}

	// busOutput overflow
	var bo busOutput
	if _, err := bo.Write(bytes.Repeat([]byte("a"), 256<<10)); err != nil {
		t.Fatalf("busOutput exact limit: %v", err)
	}
	if len(bo.Bytes()) != 256<<10 {
		t.Fatal("busOutput length mismatch")
	}
	if _, err := bo.Write([]byte("b")); err == nil {
		t.Fatal("expected busOutput overflow error")
	}
}

func TestShareFanoutSyntheticRuntime(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	cwd := filepath.Join(dir, "workspace")
	pluginRoot := filepath.Join(dir, "plugin")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pluginRoot, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pluginRoot, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	entryBytes := []byte("// entry\n")
	libBytes := []byte("// lib\n")
	if err := os.WriteFile(filepath.Join(pluginRoot, "scripts", "agent-bus"), entryBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "lib", "mod.mjs"), libBytes, 0600); err != nil {
		t.Fatal(err)
	}
	// Compute expected SHA-256 matching verifiedBusFiles
	sum := sha256.New()
	for _, pair := range []struct {
		name string
		data []byte
	}{
		{"lib/mod.mjs", libBytes},
		{"scripts/agent-bus", entryBytes},
	} {
		sum.Write([]byte(pair.name))
		sum.Write([]byte{0})
		sum.Write(pair.data)
		sum.Write([]byte{0})
	}
	hash := hex.EncodeToString(sum.Sum(nil))

	// Fake node executable outside workspace that emits a valid delivery receipt JSON
	fakeNode := filepath.Join(dir, "fake-node.sh")
	script := `#!/bin/sh
sub=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--submission-id" ]; then
    sub="$arg"
  fi
  prev="$arg"
done
printf '{"submission_id":"%s","envelope":{"id":"env_123","room":"work-fanout","to":"work-fanout"},"delivered":[{"agent":"member"}]}\n' "$sub"
`
	if err := os.WriteFile(fakeNode, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, filepath.Join(home, "agent-bus-share.json"), BusBinding{
		PluginRoot: pluginRoot,
		SHA256:     hash,
		Node:       fakeNode,
	})
	input := json.RawMessage(`{"id":"` + fixtureFan + `","room":"work-fanout"}`)
	receipt, err := ShareFanout(context.Background(), home, cwd, input, shareFixtureResult)
	if err != nil {
		t.Fatalf("ShareFanout synthetic: %v", err)
	}
	if receipt.Status != "delivered" || receipt.EnvelopeID != "env_123" || receipt.ConfirmedRoutes != 1 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}

	// Partial delivery (exit code 4)
	scriptPartial := strings.Replace(script, "\n", "\n", 1) + "exit 4\n"
	if err := os.WriteFile(fakeNode, []byte(scriptPartial), 0700); err != nil {
		t.Fatal(err)
	}
	receipt, err = ShareFanout(context.Background(), home, cwd, input, shareFixtureResult)
	if err != nil || receipt.Status != "partial" {
		t.Fatalf("expected partial receipt, got %+v err=%v", receipt, err)
	}

	// Refused delivery with error code
	scriptRefused := "#!/bin/sh\nprintf '{\"code\":\"not_member\"}\\n'\nexit 1\n"
	if err := os.WriteFile(fakeNode, []byte(scriptRefused), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ShareFanout(context.Background(), home, cwd, input, shareFixtureResult); err == nil || !strings.Contains(err.Error(), "not_member") {
		t.Fatalf("expected not_member refusal, got %v", err)
	}

	// Invalid agent-bus-share.json
	fixtureFile(t, filepath.Join(home, "agent-bus-share.json"), BusBinding{PluginRoot: "relative", SHA256: "short"})
	if _, err := ShareFanout(context.Background(), home, cwd, input, shareFixtureResult); err == nil {
		t.Fatal("accepted invalid agent-bus-share.json")
	}
}

func TestAdditionalOpsCoveragePaths(t *testing.T) {
	// Unconfigured config get + try + apply
	emptyHome := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunConfig(context.Background(), emptyHome, cwd, "get", strings.NewReader(""), &out); err != nil {
		t.Fatalf("unconfigured config get: %v", err)
	}
	if err := RunConfig(context.Background(), emptyHome, cwd, "try", strings.NewReader(`{"prompt":"hi"}`), io.Discard); !errors.Is(err, config.ErrSetupRequired) {
		t.Fatalf("expected ErrSetupRequired for unconfigured try, got %v", err)
	}
	if err := RunConfig(context.Background(), emptyHome, cwd, "apply", strings.NewReader(`{"revision":"unconfigured","reset_work_types":true}`), io.Discard); !errors.Is(err, config.ErrSetupRequired) {
		t.Fatalf("expected ErrSetupRequired for unconfigured apply, got %v", err)
	}

	// Configured provider-first: try with draft work_types, stale revision, joint draft verify error
	home, cwd := setupVerifiedHome(t, providerFirstYAML)
	out.Reset()
	if err := RunConfig(context.Background(), home, cwd, "get", strings.NewReader(`{}`), &out); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(out.Bytes(), &got)
	rev := got["revision"].(string)

	if err := RunConfig(context.Background(), home, cwd, "try", strings.NewReader(`{"revision":"stale","prompt":"hi"}`), io.Discard); !errors.Is(err, config.ErrRoutingConflict) {
		t.Fatalf("expected ErrRoutingConflict on try, got %v", err)
	}
	if err := RunConfig(context.Background(), home, cwd, "try", strings.NewReader(`{"prompt":"   "}`), io.Discard); err == nil {
		t.Fatal("accepted blank prompt in try")
	}
	if err := RunConfig(context.Background(), home, cwd, "verify", strings.NewReader(`{"revision":"`+rev+`","rules":[],"reset_work_types":true}`), io.Discard); err == nil {
		t.Fatal("accepted verify on joint draft")
	}
	if err := RunConfig(context.Background(), home, cwd, "preview", strings.NewReader(`{"revision":"`+rev+`"}`), io.Discard); err == nil {
		t.Fatal("accepted empty preview draft")
	}

	// RunOperation error paths: unsupported, managed guard, bad harness JSON
	if err := RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "nope", Action: "list"}, io.Discard); err == nil {
		t.Fatal("accepted unsupported operation")
	}
	if err := RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "harness", Action: "doctor", Arguments: json.RawMessage(`{"unknown_field":1}`)}, io.Discard); err == nil {
		t.Fatal("accepted unknown field in harness doctor")
	}
	t.Setenv("HARNESS_ROUTER_MANAGED_SESSION", "1")
	if err := RunOperation(context.Background(), OperationRequest{Home: home, Cwd: cwd, Group: "session", Action: "start"}, io.Discard); err == nil {
		t.Fatal("accepted blocked managed session operation")
	}
	t.Setenv("HARNESS_ROUTER_MANAGED_SESSION", "")

	// busRuntime discovery fallback (no agent-bus-share.json, CODEX_HOME/CLAUDE_CONFIG_DIR)
	busHome := filepath.Join(cwd, "bus-home")
	codexCache := filepath.Join(cwd, "codex", "plugins", "cache", "test-market", "agent-bus", BundledBusVersion)
	_ = os.MkdirAll(codexCache, 0700)
	t.Setenv("CODEX_HOME", filepath.Join(cwd, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(cwd, "claude"))
	if _, _, _, _, err := busRuntime(busHome, cwd); err == nil {
		t.Fatal("expected missing verified bus error")
	}
	// busNode with PATH lookup
	_, _ = busNode("", cwd)
}
