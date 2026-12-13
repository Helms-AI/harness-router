package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
)

type confirmFunc func(context.Context, config.Model, config.Rule, string, bool) (bool, float64, error)

func (f confirmFunc) ConfirmLocalRule(ctx context.Context, m config.Model, r config.Rule, p string, private bool) (bool, float64, error) {
	return f(ctx, m, r, p, private)
}
func (f confirmFunc) Classify(context.Context, config.Model, string, string) (string, error) {
	panic("tier classifier used during a native turn")
}

func newTurn(t *testing.T, prompt string) *ir.Request {
	t.Helper()
	raw := ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": prompt}}}
	r, err := ir.Parse("chat", []byte(ir.JSON(raw)), "codex", "/repo", "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func nativeConfig() *config.Config {
	c := config.Defaults()
	c.Models["decision/test"] = config.Model{Model: "decision", Protocol: "systemone", Local: true, URL: "http://127.0.0.1", MaxContext: 8192}
	c.Decision = []string{"decision/test"}
	return c
}

func TestProviderIsDefaultRegardlessOfLegacyRoutes(t *testing.T) {
	c := nativeConfig()
	e := New(confirmFunc(func(context.Context, config.Model, config.Rule, string, bool) (bool, float64, error) {
		t.Fatal("classifier invoked without a local rule")
		return false, 0, nil
	}))
	for _, prompt := range []string{"hello", "generate a title for this", "@coding review this", "@ollama summarize", "analyze this design"} {
		r := newTurn(t, prompt)
		r.Model = c.Decision[0]
		r.Tokens = c.LargeTokens + 1
		e.Commit(r, Decision{Tier: "coding"}, c.Decision[0], "", 4000)
		if d := e.Route(context.Background(), c, r); d.Destination != Provider || len(d.Chain) != 0 || d.DecisionBackend != "" {
			t.Fatalf("%s: %+v", prompt, d)
		}
	}
	if d := e.Route(context.Background(), c, newTurn(t, "@private hello")); d.Destination != Block {
		t.Fatal(d)
	}
}
func TestOnlyConfirmedCompatibleLocalRuleCanDivert(t *testing.T) {
	c := nativeConfig()
	id := c.Tiers["default"][0]
	c.Rules = []config.Rule{{Name: "Rewrite", Enabled: true, Harness: "codex", Keywords: []string{"rewrite"}, Target: id}}
	r := newTurn(t, "rewrite this sentence")
	for _, tc := range []struct {
		name       string
		allow      bool
		confidence float64
		err        error
		want       string
	}{
		{"approved", true, 0.9, nil, Local}, {"deferred", false, 1, nil, Provider}, {"uncertain", true, .1, nil, Provider}, {"unavailable", true, 1, errors.New("offline"), Provider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			e := New(confirmFunc(func(ctx context.Context, _ config.Model, rule config.Rule, prompt string, private bool) (bool, float64, error) {
				calls++
				if _, ok := ctx.Deadline(); !ok || rule.Name != "Rewrite" || prompt != r.Prompt || private {
					t.Fatal("incorrect decision input")
				}
				return tc.allow, tc.confidence, tc.err
			}))
			if d := PreviewRules(c, r); d.Destination != Pending || calls != 0 {
				t.Fatal(d)
			}
			d := e.Route(context.Background(), c, r)
			if d.Destination != tc.want || calls != 1 || d.MatchedRule != "Rewrite" || d.DecisionBackend != c.Decision[0] {
				t.Fatal(d, calls)
			}
			if tc.want == Local && (len(d.Chain) != 1 || d.Chain[0] != id || d.SelectedCandidate != id || len(d.EligibleModels) != 1 || d.EligibleModels[0] != id) {
				t.Fatal(d)
			}
		})
	}
	remote := c.Models[id]
	remote.Local = false
	c.Models["cloud"] = remote
	c.Tiers["mixed"] = []string{id, "cloud"}
	c.Rules[0].Target = "mixed"
	if d := New(nil).Route(context.Background(), c, r); d.Destination != Provider || d.DecisionBackend != "" {
		t.Fatal(d)
	}
	c.Rules[0].Target = id
	r.Vision = true
	if d := New(nil).Route(context.Background(), c, r); d.Destination != Provider || d.DecisionBackend != "" {
		t.Fatal(d)
	}
}
func TestPrivateRuleAndDeadlines(t *testing.T) {
	c := nativeConfig()
	id := c.Decision[0]
	remote := c.Models[id]
	remote.Local = false
	c.Models["cloud"] = remote
	c.Rules = []config.Rule{{Name: "Sensitive", Enabled: true, Harness: "codex", Target: "private"}}
	c.Decision = []string{"cloud", id}
	r := newTurn(t, "@private summarize")
	calls := 0
	e := New(confirmFunc(func(ctx context.Context, m config.Model, _ config.Rule, _ string, private bool) (bool, float64, error) {
		calls++
		if !m.Local || !private {
			t.Fatal("private text sent to remote decider")
		}
		return false, 1, nil
	}))
	if d := e.Route(context.Background(), c, r); d.Destination != Block || calls != 1 || e.RemoteDecisions.Load() != 0 {
		t.Fatal(d, calls)
	}
	c.Decision = []string{id}
	c.DecisionTimeout = 1
	c.Rules[0].Target = c.Tiers["private"][0]
	late := New(confirmFunc(func(ctx context.Context, _ config.Model, _ config.Rule, _ string, _ bool) (bool, float64, error) {
		<-ctx.Done()
		time.Sleep(time.Millisecond)
		return true, 1, nil
	}))
	if d := late.Route(context.Background(), c, r); d.Destination != Block {
		t.Fatal(d)
	}
}
