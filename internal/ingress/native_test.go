package ingress_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/router"
	"github.com/Helms-AI/harness-router/internal/telemetry"
	"gopkg.in/yaml.v3"
)

func TestNativeTurnSetupAndHostHandoff(t *testing.T) {
	var votes, generations atomic.Int32
	voter := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("decision path %s", r.URL.Path)
		}
		votes.Add(1)
		fmt.Fprint(w, `{"answers":{"confirm_local_rule":{"type":"noul","noul":0.99}}}`)
	})
	generator := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		generations.Add(1)
		fmt.Fprint(w, `{"id":"local-1","choices":[{"message":{"role":"assistant","content":"Hola."},"finish_reason":"stop"}]}`)
	})
	service, front := system(t, map[string]config.Model{"worker": backend(generator.URL, "chat")}, "worker")
	t.Cleanup(service.Close)
	cfg := service.Config.Load()
	cfg.RoutingMode = "provider_first"
	cfg.Models["decision"] = config.Model{URL: voter.URL, Model: "custom-voter", Protocol: "systemone", MaxContext: 8192}
	cfg.Decision = []string{"decision"}
	cfg.Rules = []config.Rule{{Name: "Translate to Spanish", Enabled: true, Keywords: []string{"translate"}, Target: "worker"}}
	b, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(service.Home, "config.yaml"), b, 0600); err != nil {
		t.Fatal(err)
	}
	if err = service.Config.Reload(service.Home); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	payload := ingress.NativeTurn{Version: 1, Harness: "claude-code", Cwd: dir, Prompt: "Explain this design"}
	const path = "/_router/native-turn"
	for _, tc := range []struct {
		url  string
		data any
	}{{path, payload}, {"/v1/chat/completions", chat("hi")}, {"/_router/test-route", obj{"prompt": "hi"}}} {
		if status, _, _ := call(t, front, tc.url, tc.data); status != 412 {
			t.Fatalf("unverified route %s returned %d", tc.url, status)
		}
	}
	fixtureAttest(t, service.Home)
	if err = service.Config.Reload(service.Home); err != nil {
		t.Fatal(err)
	}
	events, done := service.Log.Subscribe(telemetry.Filter{Harness: "claude-code"})
	defer done()
	nextEvent := func() telemetry.Event {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(3 * time.Second):
			t.Fatal("native routing event was not recorded")
			return telemetry.Event{}
		}
	}
	run := func(prompt, want string) ingress.NativeResult {
		t.Helper()
		payload.Prompt = prompt
		code, _, b := call(t, front, path, payload)
		var out ingress.NativeResult
		if code != 200 || json.Unmarshal(b, &out) != nil || out.Version != 1 || out.Action != want {
			t.Fatalf("native response %d %s", code, b)
		}
		return out
	}
	run("Explain this design", "provider")
	e := nextEvent()
	if e.Destination != "provider" || e.Backend != "" || e.Status != 0 || e.OutputTokens != 0 || e.TTFTMS != 0 || votes.Load() != 0 || generations.Load() != 0 {
		t.Fatal(e)
	}
	if answer := run("Translate hello to Spanish", "local"); answer.Text != "Hola." {
		t.Fatal(answer)
	}
	e = nextEvent()
	if e.Destination != "local" || e.Backend != "worker" || e.DecisionBackend != "decision" || e.MatchedRule != "Translate to Spanish" || e.Status != 200 || votes.Load() != 1 || generations.Load() != 1 {
		t.Fatal(e)
	}
	run("@private unrecognized task", "block")
	e = nextEvent()
	if !e.PrivacyBlocked || votes.Load() != 1 || generations.Load() != 1 {
		t.Fatal(e)
	}
	payload.HasAttachments = true
	run("Translate my attachment", "provider")
	if generations.Load() != 1 {
		t.Fatal("an incomplete prompt ran locally")
	}
	nextEvent()
	// Switch the decision service without changing the client, rule or worker.
	// The replacement passes setup and declines the same translation prompt.
	replacement := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string
			State struct{ Request string }
		}
		if r.URL.Path != "/v1/systemone" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "another-model" {
			t.Errorf("unexpected replacement decision request at %s", r.URL.Path)
			http.Error(w, "invalid request", 400)
			return
		}
		p := 0.01
		if req.State.Request == "Convert the word apricot to uppercase." {
			p = 0.99
		}
		fmt.Fprintf(w, `{"answers":{"confirm_local_rule":{"type":"noul","noul":%.2f}}}`, p)
	})
	model := config.Model{URL: replacement.URL + "/v1", Model: "another-model", Protocol: "systemone"}
	if err := config.CompleteSetup(service.Home, "custom/another", model, func(c *config.Config) error {
		return router.VerifyDecisionModels(context.Background(), c, egress.New())
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Config.Reload(service.Home); err != nil {
		t.Fatal(err)
	}
	payload.HasAttachments = false
	run("Translate hello to Spanish", "provider")
	e = nextEvent()
	if e.MatchedRule != "Translate to Spanish" || e.DecisionBackend != "custom/another" || e.DecisionFallback || votes.Load() != 1 || generations.Load() != 1 {
		t.Fatalf("decision model swap did not take effect: %+v", e)
	}
	if err = os.Remove(filepath.Join(service.Home, config.SetupFile)); err != nil {
		t.Fatal(err)
	}
	if err = service.Config.Reload(service.Home); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := call(t, front, path, payload); status != 412 {
		t.Fatal("revoked setup continued")
	}
}
