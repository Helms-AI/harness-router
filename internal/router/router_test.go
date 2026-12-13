package router

import (
	"context"
	"errors"
	bundle "github.com/Helms-AI/harness-router"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ir"
	"os"
	"strings"
	"testing"
	"time"
)

type classify func(context.Context, config.Model, string, string) (string, error)

func (f classify) Classify(ctx context.Context, m config.Model, q, p string) (string, error) {
	return f(ctx, m, q, p)
}
func TestToolContinuationsSkipDecision(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	for _, p := range []string{"anthropic", "chat", "responses", "gemini"} {
		t.Run(p, func(t *testing.T) {
			e := New(classify(func(context.Context, config.Model, string, string) (string, error) {
				t.Fatal("decisioner called")
				return "", nil
			}))
			r, err := fixture(Fixture{Protocol: p, Continuation: true})
			if p == "gemini" {
				r, err = ir.Parse("gemini", []byte(`{"contents":[{"role":"user","parts":[{"text":"run it"}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"output":"found"}}}]}]}`), "h", "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			e.Commit(r, Decision{Tier: "coding"}, c.Tiers["coding"][0], "", 200)
			d := e.Route(context.Background(), c, r)
			if d.Stage != "sticky" || d.Tier != "coding" || len(d.Chain) != 1 {
				t.Fatal(d)
			}
		})
	}
}
func TestDecisionFallbacks(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	r, _ := fixture(Fixture{Prompt: "pick an option"})
	e := New(classify(func(ctx context.Context, _ config.Model, _, _ string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}))
	start := time.Now()
	d := e.Route(context.Background(), c, r)
	if !d.Fallback || d.Tier != "default" || time.Since(start) >= 2*time.Second {
		t.Fatal(d)
	}
	for _, raw := range []string{`{"tier":"coding","confidence":1}`, `{"tier":"coding","confidence":1,"reason":"fine"} {}`, `{"tier":"coding","confidence":5,"reason":"fine"}`} {
		e.Client = classify(func(context.Context, config.Model, string, string) (string, error) { return raw, nil })
		if d = e.Route(context.Background(), c, r); !d.Fallback || d.SchemaValid {
			t.Fatal(d)
		}
	}
	e.Client = classify(func(context.Context, config.Model, string, string) (string, error) {
		return `{"tier":"coding","confidence":0.1,"reason":"Ambiguous request"}`, nil
	})
	if d = e.Route(context.Background(), c, r); !d.Fallback || !d.SchemaValid || d.Tier != "default" || d.Confidence != 0.1 {
		t.Fatalf("unexpected low-confidence decision: %+v", d)
	}
}
func TestPrivacyPrecedesOverrideAndCapabilityFilter(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	remote := config.Model{URL: "https://example.com", Model: "api", Protocol: "chat", Tools: true, MaxContext: 1000000}
	c.Models["cloud/api"] = remote
	c.Decision = []string{"cloud/api"}
	e := New(classify(func(context.Context, config.Model, string, string) (string, error) {
		t.Fatal("private prompt egress")
		return "", errors.New("called")
	}))
	c.PrivatePaths = []string{"/private/repo"}
	for _, q := range []string{"@reasoning password=calibrationSecret", "@cloud work with this"} {
		r, _ := fixture(Fixture{Prompt: q, Model: "cloud/api"})
		r.Cwd = "/private/repo/sub"
		d := e.Route(context.Background(), c, r)
		if !d.Private || d.Stage != "A" || len(d.Chain) != 1 || !c.Models[d.Chain[0]].Local {
			t.Fatal(d)
		}
		r.Vision = true
		if len(e.Route(context.Background(), c, r).Chain) != 0 {
			t.Fatal("private vision fallback escaped")
		}
	}
}
func TestColdVsWarmTurn(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	c.Stickiness = "turn"
	e := New(classify(func(context.Context, config.Model, string, string) (string, error) {
		return `{"tier":"coding","confidence":0.75,"reason":"Code work"}`, nil
	}))
	r, _ := fixture(Fixture{Prompt: "fix this"})
	e.Commit(r, Decision{Tier: "reasoning"}, c.Tiers["reasoning"][0], "", 4000)
	if d := e.Route(context.Background(), c, r); d.Stage != "sticky" || d.Tier != "reasoning" {
		t.Fatal(d)
	}
}
func TestLiveCalibration(t *testing.T) {
	base := os.Getenv("HARNESS_ROUTER_LIVE_DECISION_URL")
	if base == "" {
		t.Skip("set direct local Ollama URL for live verification")
	}
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	id := c.Decision[0]
	m := c.Models[id]
	m.URL = base
	c.Models[id] = m
	cli := egress.New()
	Warm(context.Background(), c, cli)
	s, e := Evaluate(context.Background(), c, cli, bundle.Eval)
	if e != nil {
		t.Fatal(e)
	}
	for _, row := range s.Cases {
		t.Log(row.Name, row.Decision.Tier, row.Decision.Reason, row.Decision.DecisionMS, row.Correct)
	}
	t.Logf("accuracy %.3f schema %.3f p50 %.2f p95 %.2f remote private %d", s.Accuracy, s.Schema, s.P50, s.P95, s.RemotePrivate)
	if !s.Passed {
		t.Fatal("calibration failed")
	}
}
func BenchmarkStageAWithIR(b *testing.B) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	e := New(nil)
	raw := []byte(`{"model":"coding","messages":[{"role":"system","content":"You are a coding assistant."},{"role":"user","content":"` + strings.Repeat("review this implementation ", 48) + `"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r, err := ir.Parse("chat", raw, "codex", "/work/repo", "/work/repo")
		if err != nil {
			b.Fatal(err)
		}
		if d := e.Route(context.Background(), c, r); d.Stage != "A" {
			b.Fatal(d)
		}
	}
}

func TestStickyPrimaryRetainsCompatibleFailover(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	pinned := c.Decision[0]
	c.Models["second"] = c.Models[pinned]
	unsupported := c.Models[pinned]
	unsupported.Tools = false
	c.Models["notool"] = unsupported
	c.Tiers["coding"] = []string{"notool", "second", pinned}
	r, err := fixture(Fixture{Protocol: "chat", Continuation: true})
	if err != nil {
		t.Fatal(err)
	}
	e := New(nil)
	e.Commit(r, Decision{Tier: "coding"}, pinned, "", 100)
	d := e.Route(context.Background(), c, r)
	if d.Stage != "sticky" || len(d.Chain) != 2 || d.Chain[0] != pinned || d.Chain[1] != "second" {
		t.Fatal(d)
	}
}
