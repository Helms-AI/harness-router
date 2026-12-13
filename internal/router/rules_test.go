package router

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
)

func TestWorkRuleOrderSelectorsAndSessionAffinity(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	root := t.TempDir()
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	local := c.Decision[0]
	c.Rules = []config.Rule{
		{Name: "Off", Keywords: []string{"review"}, Target: "reasoning"},
		{Name: "Review", Enabled: true, Harness: "codex", Workspace: canonical, Keywords: []string{"PATCH [v2].", "ΟΣ"}, Target: local},
		{Name: "Other requests", Enabled: true, Harness: "codex", Target: "trivial"},
	}
	c.PrepareRules()
	r, err := ir.Parse("responses", []byte(`{"input":"Generate a title for patch [V2]. Please review."}`), "codex", filepath.Join(canonical, "sub"), canonical)
	if err != nil {
		t.Fatal(err)
	}
	e := New(classify(func(context.Context, config.Model, string, string) (string, error) {
		t.Fatal("unexpected classifier call")
		return "", nil
	}))
	e.Commit(r, Decision{Tier: "coding"}, local, "", 0)
	check := func(d Decision, name, tier string) {
		t.Helper()
		if d.Stage != "A" || d.MatchedRule != name || d.Tier != tier || !slices.Equal(d.Chain, []string{local}) || d.Fallback {
			t.Fatalf("got %+v, wanted %q => %q", d, name, tier)
		}
		if d.MetadataReason() != "Matched work rule "+name || strings.Contains(d.MetadataReason(), "Please review") {
			t.Fatalf("unsafe or missing attribution: %q", d.MetadataReason())
		}
	}
	check(e.Route(context.Background(), c, r), "Review", local)
	check(PreviewRules(c, r), "Review", local)
	r.Cwd = canonical + "-sibling"
	check(PreviewRules(c, r), "Other requests", "trivial")
	r.Cwd = canonical
	r, _ = ir.Parse("responses", []byte(`{"input":"οσ or ος"}`), "codex", canonical, "")
	check(PreviewRules(c, r), "Review", local)
	r.Harness = "Codex"
	if d := PreviewRules(c, r); d.MatchedRule != "" || d.Stage != "B" || d.Reason != "Automatic classification required" || d.Fallback || d.Tier != "" || len(d.Chain) != 0 {
		t.Fatalf("unmatched preview %+v", d)
	}
	b, err := json.Marshal(PreviewRules(c, r))
	if err != nil || !strings.Contains(string(b), `"chain":[]`) || strings.Contains(string(b), "matched_rule") {
		t.Fatalf("ambiguous preview JSON %s", b)
	}
}

func TestRuleReadsOnlyLatestHumanText(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	c.Rules = []config.Rule{{Name: "Review", Enabled: true, Keywords: []string{"REVIEW"}, Target: "coding"}}
	for _, tc := range []struct {
		name, proto, raw string
		match            bool
	}{
		{"earlier turn and system", "chat", `{"messages":[{"role":"system","content":"review"},{"role":"user","content":"review this"},{"role":"assistant","content":"Done"},{"role":"user","content":"hello"}]}`, false},
		{"image only after matching turn", "responses", `{"input":[{"role":"user","content":"review"},{"role":"assistant","content":"Fine"},{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,YQ=="}]}]}`, false},
		{"tools declare phrase", "responses", `{"input":"hello","tools":[{"type":"function","name":"review"}]}`, false},
		{"assistant tail", "chat", `{"messages":[{"role":"user","content":"review"},{"role":"assistant","content":"review result"}]}`, false},
		{"tool result", "responses", `{"input":[{"role":"user","content":"review"},{"type":"function_call_output","call_id":"1","output":"review"}]}`, false},
		{"text blocks", "anthropic", `{"messages":[{"role":"user","content":[{"type":"text","text":"please"},{"type":"text","text":"ReViEw"}]}]}`, true},
		{"gemini parts", "gemini", `{"contents":[{"role":"user","parts":[{"text":"review this"}]}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ir.Parse(tc.proto, []byte(tc.raw), "h", "", "")
			if err != nil {
				t.Fatal(err)
			}
			d := PreviewRules(c, r)
			if (d.MatchedRule != "") != tc.match {
				t.Fatalf("unexpected decision %+v", d)
			}
		})
	}
}

func TestRulePreservesHardRoutingAndPreviewIsReadOnly(t *testing.T) {
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	local := c.Decision[0]
	c.Rules = []config.Rule{{Name: "All codex", Enabled: true, Harness: "codex", Target: "coding"}}
	for _, tc := range []struct {
		name, raw, tier, stage string
	}{
		{"sensitive", `{"input":"password=example_secret"}`, "private", "A"},
		{"explicit tier", `{"model":"reasoning","input":"please review"}`, "reasoning", "A"},
		{"explicit model", `{"model":"` + local + `","input":"please review"}`, local, "A"},
		{"inline", `{"input":"@reasoning please review"}`, "reasoning", "A"},
		{"inline provider", `{"input":"@ollama please review"}`, "default", "A"},
		{"oversize", `{"input":"` + strings.Repeat("a", 65000) + `"}`, "large_context", "A"},
		{"continuation", `{"input":[{"type":"function_call_output","call_id":"c","output":"review"}]}`, "default", "sticky"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ir.Parse("responses", []byte(tc.raw), "codex", "", "")
			if err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(r)
			d := PreviewRules(c, r)
			after, _ := json.Marshal(r)
			if d.Tier != tc.tier || d.Stage != tc.stage || d.MatchedRule != "" || string(before) != string(after) {
				t.Fatalf("bad preview or mutated request: %+v", d)
			}
			live := New(nil).Route(context.Background(), c, r)
			if live.Tier != d.Tier || live.Private != d.Private || live.Stage != d.Stage || live.MatchedRule != "" {
				t.Fatalf("preview %+v and live %+v disagree", d, live)
			}
		})
	}
	c.Rules[0].Target = "private"
	r, _ := ir.Parse("responses", []byte(`{"input":"check docs","tools":[{"type":"web_search_preview"}]}`), "codex", "", "")
	if d := New(nil).Route(context.Background(), c, r); !d.Private || d.MatchedRule != "All codex" || len(d.Chain) != 0 || !strings.Contains(d.Reason, "blocked") {
		t.Fatalf("private work rule lost egress protection: %+v", d)
	}
	c.Rules[0].Target = local
	for _, field := range []string{"vision", "reasoning", "context", "tools"} {
		r, _ := ir.Parse("responses", []byte(`{"input":"hello"}`), "codex", "", "")
		switch field {
		case "vision":
			r.Vision = true
		case "reasoning":
			r.Reasoning = true
		case "context":
			r.OutputBudget = c.Models[local].MaxContext
		case "tools":
			r.NeedsTools = true
			m := c.Models[local]
			m.Tools = false
			c.Models[local] = m
		}
		if d := PreviewRules(c, r); d.MatchedRule != "All codex" || len(d.Chain) != 0 {
			t.Fatalf("%s eligibility bypassed: %+v", field, d)
		}
	}
}
