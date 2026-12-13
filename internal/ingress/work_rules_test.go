package ingress_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/telemetry"
)

func TestMatchedWorkRuleDispatchAndTrace(t *testing.T) {
	reviewer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"review","choices":[{"message":{"role":"assistant","content":"Reviewed"},"finish_reason":"stop"}]}`)
	})
	fallback := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected default model call for matched work rule")
		w.WriteHeader(http.StatusInternalServerError)
	})
	api, front := system(t, map[string]config.Model{
		"local/default": backend(fallback.URL, "chat"),
		"local/review":  backend(reviewer.URL, "chat"),
	}, "local/default")
	cfg := *api.Config.Load()
	cfg.Rules = []config.Rule{{
		Name: "Review changes", Enabled: true, Harness: "codex",
		Keywords: []string{"review this change"}, Target: "local/review",
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.PrepareRules()
	api.Config.Store(&cfg)
	events, unsubscribe := api.Log.Subscribe(telemetry.Filter{Harness: "codex"})
	defer unsubscribe()
	request := chat("Please review this change.")
	request["model"] = "auto"
	status, _, response := call(t, front, "/h/codex/v1/chat/completions", request)
	if status != http.StatusOK {
		t.Fatalf("gateway returned %d: %s", status, response)
	}
	select {
	case event := <-events:
		if event.MatchedRule != "Review changes" || event.Stage != "A" || event.Backend != "local/review" || event.Status != http.StatusOK {
			t.Fatalf("wrong decision metadata: %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("matched rule did not reach the live trace feed")
	}
}
