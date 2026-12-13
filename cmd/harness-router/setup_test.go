package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/egress"
	"github.com/ryanhelms/harness-router/internal/router"
	"github.com/ryanhelms/harness-router/internal/spi"
)

func systemOneProbe(t *testing.T, r *http.Request, model string, refuse bool) []byte {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" {
		t.Fatalf("setup sent a non-decision request to %s", r.URL.Path)
	}
	var req struct {
		Model     string
		State     struct{ Request string }
		Questions map[string]struct{ Type string }
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != model || req.State.Request == "" || req.Questions["confirm_local_rule"].Type != "noul" {
		t.Fatal("unexpected typed decision probe", err)
	}
	probability := 0.01
	if !refuse && strings.Contains(req.State.Request, "the word apricot") {
		probability = 0.99
	}
	b, err := json.Marshal(map[string]any{"answers": map[string]any{"confirm_local_rule": map[string]any{"type": "noul", "noul": probability}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLocalSetupCLIProbesBeforeWriting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_SPI_HOME", t.TempDir())
	t.Setenv("HARNESS_ROUTER_TOKEN", "test-token")
	var shows, votes atomic.Int32
	var refuse atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/show":
			shows.Add(1)
			io.WriteString(w, `{"model_info":{"general.architecture":"qwen35"},"capabilities":["decision"]}`)
		case "/v1/systemone":
			votes.Add(1)
			w.Write(systemOneProbe(t, r, "tev1:4b", refuse.Load()))
		default:
			t.Error("unexpected request", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer model.Close()
	try := func(args ...string) error {
		return setupDecision(context.Background(), home, args, strings.NewReader(""), io.Discard, egress.New())
	}
	if err := try(); err == nil || shows.Load() != 0 || votes.Load() != 0 {
		t.Fatal("setup did work without a choice")
	}
	if _, err := os.Stat(filepath.Join(home, "config.yaml")); !os.IsNotExist(err) {
		t.Fatal("setup synthesized a choice")
	}
	if err := try("--provider", "local", "--model", "tev1:4b", "--local-url", model.URL); err != nil {
		t.Fatal(err)
	}
	descriptor := filepath.Join(os.Getenv("HARNESS_SPI_HOME"), "contracts", spi.ContractAgentInvocation, "providers", "harness-router.json")
	data, err := os.ReadFile(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	var provider spi.ProviderDescriptor
	if err := json.Unmarshal(data, &provider); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil || provider.Contract != spi.ContractAgentInvocation || provider.Exec == nil || provider.Exec.Command != executable {
		t.Fatalf("setup did not register the invocation executable: %+v, %v", provider, err)
	}
	if shows.Load() != 1 || votes.Load() != 3 {
		t.Fatalf("local checks=%d votes=%d", shows.Load(), votes.Load())
	}
	previous, _ := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err := try("--current"); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	if err := try("--current"); err == nil {
		t.Fatal("incorrect decisioner accepted")
	}
	now, _ := os.ReadFile(filepath.Join(home, "config.yaml"))
	store := new(config.Store)
	if err := store.Reload(home); err != nil || store.Load().SetupVerified() || string(now) != string(previous) {
		t.Fatal("failed verification changed policy or left active receipt", err)
	}
}

type setupTransport func(*http.Request) (*http.Response, error)

func (f setupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSubQPresetVerifiesRemoteWithoutLocalEngine(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_SPI_HOME", t.TempDir())
	t.Setenv("SUBQ_API_KEY", "fixture-secret")
	t.Setenv("HARNESS_ROUTER_TOKEN", "fixture-token")
	calls := 0
	cli := egress.New()
	cli.HTTP.Transport = setupTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://api.subq.ai/v1/systemone" || r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Fatal("unexpected endpoint or authentication")
		}
		raw := systemOneProbe(t, r, subqModel, false)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	})
	if err := setupDecision(context.Background(), home, []string{"--provider", "subq", "--model", subqModel}, strings.NewReader(""), io.Discard, cli); err != nil {
		t.Fatal(err)
	}
	s := new(config.Store)
	if err := s.Reload(home); err != nil || !s.Load().SetupVerified() || calls != 2 {
		t.Fatal("unverified SubQ setup", err, calls)
	}
	for _, name := range []string{"config.yaml", config.SetupFile} {
		b, err := os.ReadFile(filepath.Join(home, name))
		if err != nil || strings.Contains(string(b), "fixture-secret") {
			t.Fatal("remote credential persisted", err)
		}
	}
}

func TestSetupSwitchesSystemOneProvidersWithoutOverwritingAliases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_SPI_HOME", t.TempDir())
	t.Setenv("HARNESS_ROUTER_TOKEN", "fixture-token")
	t.Setenv("TEST_PLUGIN_DECISION_BEARER", "fixture-key")
	cli := egress.New()
	var calls []string
	cli.HTTP.Transport = setupTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Host+r.URL.Path)
		raw := []byte(`{"model_info":{"general.architecture":"test"},"capabilities":["decision"]}`)
		if r.URL.Path != "/api/show" {
			raw = systemOneProbe(t, r, "fixture-voter", false)
		}
		want := ""
		if r.URL.Host == "decision.example" {
			want = "Bearer fixture-key"
		}
		if r.Header.Get("Authorization") != want {
			t.Fatal("credential sent to wrong provider")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	})
	try := func(args ...string) error {
		return setupDecision(context.Background(), home, args, strings.NewReader(""), io.Discard, cli)
	}
	if err := try("--provider", "local", "--model", "fixture-voter", "--local-url", "http://127.0.0.1:1234"); err != nil {
		t.Fatal(err)
	}
	if err := try("--provider", "systemone", "--model", "fixture-voter", "--url", "https://decision.example/v1", "--key-env", "TEST_PLUGIN_DECISION_BEARER", "--id", "work-voter"); err != nil {
		t.Fatal(err)
	}
	s := new(config.Store)
	check := func(id string, n int) {
		t.Helper()
		if err := s.Reload(home); err != nil || !s.Load().SetupVerified() || len(s.Load().Decision) != 1 || s.Load().Decision[0] != id || len(s.Load().Models) != n {
			t.Fatal("wrong selected or retained definitions", err)
		}
	}
	check("work-voter", 2)
	n := len(calls)
	if err := try("--provider", "systemone", "--model", "fixture-voter", "--url", "https://other.example", "--id", "work-voter"); err == nil || len(calls) != n {
		t.Fatal("replaced an occupied alias")
	}
	check("work-voter", 2)
	if err := try("--provider", "systemone", "--model", "fixture-voter", "--url", "http://127.0.0.1:5678"); err != nil {
		t.Fatal(err)
	}
	check("systemone/fixture-voter", 3)
	if m := s.Load().Models["systemone/fixture-voter"]; m.Local || !m.DecisionOnly() || m.KeyEnv != "" {
		t.Fatal("generic loopback was trusted as Ollama")
	}
	if err := try("--id", "ollama/fixture-voter"); err != nil {
		t.Fatal(err)
	}
	check("ollama/fixture-voter", 3)
	if err := try("--id", "work-voter"); err != nil {
		t.Fatal(err)
	}
	check("work-voter", 3)
}

func TestCustomSetupRejectsAmbiguousOrUnsafeOptionsBeforeIO(t *testing.T) {
	for _, bad := range []setupChoice{
		{provider: "systemone", model: "typed", remoteURL: "http://remote.example"},
		{provider: "systemone", model: "typed", remoteURL: "http://localhost"},
		{provider: "systemone", model: "typed", remoteURL: "https://u:p@host"},
		{provider: "systemone", model: "typed", remoteURL: "https://host?q=v"},
		{provider: "systemone", model: "typed", remoteURL: "https://host", keyEnv: "MY-KEY"},
		{provider: "local", model: "typed", remoteURL: "https://host"},
		{provider: "subq", model: "subq-savant-1.4"},
		{provider: "systemone", id: "bad alias", model: "typed", remoteURL: "https://host"},
	} {
		if _, _, err := bad.selection(t.TempDir()); err == nil {
			t.Fatal("invalid selection accepted")
		}
	}
}

func TestLocalSetupRejectsChatOnlyWeightsBeforeAnyDecision(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_SPI_HOME", t.TempDir())
	cli := egress.New()
	var calls int
	cli.HTTP.Transport = setupTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/api/show" {
			t.Fatal("setup attempted inference with chat-only weights")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"model_info":{"general.architecture":"qwen2"},"capabilities":["completion"]}`)), Header: make(http.Header)}, nil
	})
	args := []string{"--provider", "local", "--model", "qwen2.5:1.5b", "--local-url", "http://127.0.0.1:1234"}
	if err := setupDecision(context.Background(), home, args, strings.NewReader(""), io.Discard, cli); err == nil || calls != 1 {
		t.Fatal("chat-only model was accepted or contacted for a verdict", err)
	}
	for _, file := range []string{"config.yaml", config.SetupFile} {
		if _, err := os.Stat(filepath.Join(home, file)); !os.IsNotExist(err) {
			t.Fatal("failed setup wrote router settings or proof")
		}
	}
}

func TestDashboardProbeRejectsMalformedTypedRepliesWithoutRevokingSetup(t *testing.T) {
	home := t.TempDir()
	c := egress.New()
	var broken string
	c.HTTP.Transport = setupTransport(func(r *http.Request) (*http.Response, error) {
		raw := broken
		if raw == "" {
			raw = string(systemOneProbe(t, r, "typed", false))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw)), Header: make(http.Header)}, nil
	})
	if err := config.PrepareDashboard(home, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	s := new(config.Store)
	if err := s.Reload(home); err != nil {
		t.Fatal(err)
	}
	view, err := s.DecisionPolicyView(home)
	if err != nil || view.SetupVerified || len(view.AvailableModels) != 0 || len(view.DecisionModels) != 0 {
		t.Fatal("fresh home had an implicit selection", err)
	}
	model := config.Model{URL: "https://example.invalid/v1", Model: "typed", Protocol: "systemone"}
	policy := config.DecisionPolicy{Models: []string{"typed"}, Definitions: map[string]config.Model{"typed": model}, MinConfidence: .75, TimeoutMS: 500}
	probe := func(cfg *config.Config) error { return router.VerifyDecisionModels(context.Background(), cfg, c) }
	if err := s.SaveDecisionPolicy(home, view.Revision, policy, probe, nil); err != nil {
		t.Fatal(err)
	}
	ready, err := s.DecisionPolicyView(home)
	if err != nil || !ready.SetupVerified {
		t.Fatal("valid policy unavailable", err)
	}
	for _, reply := range []string{
		`{}`,
		`{"answers":{"confirm_local_rule":{"type":"noul","noul":"0.99"}}}`,
		`{"answers":{"confirm_local_rule":{"type":"noul","noul":2}}}`,
		`{"answers":{"confirm_local_rule":{"type":"noul","noul":0.99}}}{}`,
		`{"choices":[{"message":{"content":"local"}}]}`,
	} {
		broken = reply
		if err := s.SaveDecisionPolicy(home, ready.Revision, policy, probe, nil); !errors.Is(err, config.ErrDecisionVerification) {
			t.Fatal("malformed verdict passed", err)
		}
		after, err := s.DecisionPolicyView(home)
		if err != nil || !after.SetupVerified || after.Revision != ready.Revision {
			t.Fatal("invalid reply disturbed verified selection", err)
		}
	}
}
