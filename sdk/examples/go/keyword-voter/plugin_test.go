package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"testing"

	"github.com/ryanhelms/harness-router/sdk/go/contract/voterv1"
	"github.com/ryanhelms/harness-router/sdk/go/rpc"
	"github.com/ryanhelms/harness-router/sdk/go/serve"
	"github.com/ryanhelms/harness-router/sdk/go/testkit"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

func rule(keywords ...string) voterv1.Rule {
	if keywords == nil {
		keywords = []string{}
	}
	return voterv1.Rule{Name: "r", Keywords: keywords, Target: "local"}
}

func TestKeywordVoter(t *testing.T) {
	ctx := context.Background()
	v := Voter{}

	d, err := v.Describe(ctx, voterv1.DescribeRequest{})
	if err != nil || d.Validate() != nil || len(d.Questions) != 2 {
		t.Fatalf("Describe = %+v, %v", d, err)
	}

	confirm := []struct {
		name  string
		rule  voterv1.Rule
		human string
		want  voterv1.Decision
		conf  voterv1.Probability
	}{
		{"keyword present", rule("readme"), "Please fix the README typo", voterv1.DecisionLocal, ConfidenceHit},
		{"phrase present", rule("unit test", "lint"), "write a unit  test for parse", voterv1.DecisionLocal, ConfidenceHit},
		{"word, not substring", rule("test"), "the latest build", voterv1.DecisionProvider, ConfidenceMiss},
		{"keyword absent", rule("readme"), "design a new cache", voterv1.DecisionProvider, ConfidenceMiss},
		{"no keywords", rule(), "anything", voterv1.DecisionProvider, 0},
		{"empty text", rule("readme"), "", voterv1.DecisionProvider, ConfidenceMiss},
	}
	for _, c := range confirm {
		got, err := v.ConfirmRule(ctx, voterv1.ConfirmRuleRequest{Rule: c.rule, LatestHuman: c.human})
		if err != nil || got.Validate() != nil {
			t.Errorf("%s: %+v, %v", c.name, got, err)
			continue
		}
		if got.Decision != c.want || got.Confidence != c.conf {
			t.Errorf("%s: got %s %.2f, want %s %.2f", c.name, got.Decision, got.Confidence, c.want, c.conf)
		}
	}

	types := []voterv1.WorkType{
		{ID: "docs", Name: "Documentation", Description: "Write or fix docs.", PositiveExamples: []string{"update the readme"}},
		{ID: "code-review", Name: "Code review", Description: "Review a diff."},
		{ID: "x", Name: "?", Description: "No usable keywords."},
	}
	s, err := v.ScoreWorkTypes(ctx, voterv1.ScoreWorkTypesRequest{WorkTypes: types, Prompt: "Please review this code and update the README"})
	if err != nil || s.Validate() != nil {
		t.Fatalf("ScoreWorkTypes = %+v, %v", s, err)
	}
	got := map[voterv1.WorkTypeID]voterv1.Probability{}
	for _, m := range s.Matches {
		if math.IsNaN(float64(m.Probability)) {
			t.Errorf("%s: NaN probability", m.WorkType)
		}
		got[m.WorkType] = m.Probability
	}
	if len(s.Matches) != len(types) {
		t.Errorf("matches = %+v, want one per work type", s.Matches)
	}
	if got["code-review"] != 1 {
		t.Errorf("code-review = %v, want 1 (every keyword present)", got["code-review"])
	}
	if p := got["docs"]; p <= 0 || p >= 1 {
		t.Errorf("docs = %v, want between 0 and 1", p)
	}
	if got["x"] != 0 {
		t.Errorf("x = %v, want 0 (no keywords)", got["x"])
	}

	empty, err := v.ScoreWorkTypes(ctx, voterv1.ScoreWorkTypesRequest{WorkTypes: []voterv1.WorkType{}, Prompt: "hi"})
	if err != nil || empty.Matches == nil || len(empty.Matches) != 0 {
		t.Errorf("no work types: %+v, %v; want an empty, non-nil list", empty, err)
	}
}

func TestKeywordVoterConformance(t *testing.T) {
	testkit.RunConformance(t, Plugin{}, "voter.v1")
}

func TestKeywordVoterRegister(t *testing.T) {
	h := testkit.NewHost(t)
	if err := h.Register(Plugin{}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	cs := h.Contributions()
	if len(cs) != 1 || cs[0].Slot != "kernel.decision.voter" || cs[0].Contract != "voter.v1" || len(h.Declarations()) != 0 {
		t.Fatalf("contributions = %+v, declarations = %+v", cs, h.Declarations())
	}
	m := Plugin{}.Manifest()
	if m.ID != "keyword-voter" || m.Schema != wire.SchemaVersionValue || len(m.Grants) != 1 || m.Grants[0] != "prompt.read" {
		t.Errorf("manifest = %+v", m)
	}
}

// TestKeywordVoterServe runs the plugin through serve over pipes, as the
// process host does.
func TestKeywordVoterServe(t *testing.T) {
	toPlugin, hostOut := io.Pipe()
	hostIn, fromPlugin := io.Pipe()
	host := rpc.NewPeer(hostIn, hostOut)
	done := make(chan error, 1)
	go func() { done <- serve.Serve(context.Background(), Plugin{}, toPlugin, fromPlugin) }()
	defer func() {
		_ = host.Close()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	}()

	ctx := context.Background()
	var m wire.Manifest
	if err := host.Call(ctx, "initialize", map[string]any{"schema": "0.1"}, &m); err != nil || m.ID != "keyword-voter" {
		t.Fatalf("initialize = %+v, %v", m, err)
	}
	var out wire.SlotReplies
	err := host.Call(ctx, "slot.call", map[string]any{
		"slot": "kernel.decision.voter", "method": "confirm_rule", "labels": []string{"prompt"}, "deadline_ms": 5000,
		"params": json.RawMessage(`{"rule":{"name":"docs","harness":"","workspace_matched":false,"keywords":["readme"],"target":"local"},"latest_human":"fix the readme"}`),
	}, &out)
	if err != nil || len(out.Replies) != 1 {
		t.Fatalf("slot.call = %+v, %v", out, err)
	}
	var rep voterv1.ConfirmRuleReply
	if err := json.Unmarshal(out.Replies[0].Value, &rep); err != nil || rep.Decision != voterv1.DecisionLocal {
		t.Errorf("reply = %+v, %v", rep, err)
	}
}
