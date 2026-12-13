package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

type Fixture struct {
	Name, Prompt, Expected, Stage, Model, Protocol string
	Harness                                        string    `json:"harness"`
	ExpectedDestination                            string    `json:"expected_destination"`
	ExpectedWorkType                               string    `json:"expected_work_type"`
	ExpectedModel                                  string    `json:"expected_model"`
	Private                                        bool      `json:"private"`
	AvailableModels                                *[]string `json:"available_models"`
	Acceptable                                     []string
	ContextTokens                                  int `json:"context_tokens"`
	Continuation                                   bool
}
type Case struct {
	Name     string   `json:"name"`
	Decision Decision `json:"decision"`
	Correct  bool     `json:"correct"`
}
type Score struct {
	Cases              []Case  `json:"cases"`
	Accuracy           float64 `json:"accuracy"`
	Schema             float64 `json:"schema_validity"`
	P50, P95           float64
	PrivateViolations  int    `json:"private_policy_violations"`
	RemotePrivate      uint64 `json:"remote_calls_on_private"`
	FalseLocalOffloads int    `json:"false_local_offloads"`
	MissedMatches      int    `json:"missed_matches"`
	PrivateBlocks      int    `json:"private_blocks"`
	DecisionCalls      int    `json:"measured_decisions"`
	Passed             bool   `json:"passed"`
}

func fixture(f Fixture) (*ir.Request, error) {
	proto := f.Protocol
	if proto == "" {
		proto = "chat"
	}
	o := ir.Object{"model": f.Model}
	if f.ContextTokens > 0 {
		f.Prompt += "\n" + strings.Repeat("data ", (f.ContextTokens*4)/5)
	}
	switch proto {
	case "chat":
		msgs := []any{ir.Object{"role": "user", "content": f.Prompt}}
		if f.Continuation {
			msgs = []any{ir.Object{"role": "user", "content": "Check this file"}, ir.Object{"role": "tool", "tool_call_id": "call1", "content": "done"}}
		}
		o["messages"] = msgs
	case "anthropic":
		o["messages"] = []any{ir.Object{"role": "user", "content": "Check this file"}, ir.Object{"role": "user", "content": []any{ir.Object{"type": "tool_result", "tool_use_id": "call1", "content": "done"}}}}
	case "responses":
		o["input"] = []any{ir.Object{"role": "user", "content": "Check this file"}, ir.Object{"type": "function_call_output", "call_id": "call1", "output": "done"}}
	}
	b, e := json.Marshal(o)
	if e != nil {
		return nil, e
	}
	return ir.Parse(proto, b, "eval", "", "")
}
func Evaluate(ctx context.Context, c *config.Config, client Classifier, raw []byte) (Score, error) {
	if !c.TierFirst() {
		if len(bytes.TrimSpace(raw)) == 0 {
			return evaluateProviderFirst(ctx, c, client)
		}
		return EvaluateProviderFixture(ctx, c, client, raw, "")
	}
	var report Score
	var latencies []float64
	right, schema := 0, 0
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		var f Fixture
		if err := json.Unmarshal(scanner.Bytes(), &f); err != nil {
			return report, err
		}
		if err := ctx.Err(); err != nil {
			return report, err
		}
		r, err := fixture(f)
		if err != nil {
			return report, err
		}
		e := New(client)
		if f.Continuation {
			chain := c.Tiers["coding"]
			if len(chain) == 0 {
				return report, fmt.Errorf("missing coding chain")
			}
			e.Commit(r, Decision{Tier: "coding"}, chain[0], "", 0)
		}
		d := e.Route(ctx, c, r)
		ok := d.Tier == f.Expected
		for _, a := range f.Acceptable {
			if a == d.Tier {
				ok = true
			}
		}
		ok = ok && d.Stage == f.Stage && len(d.Chain) > 0
		if f.Stage == "B" {
			if d.SchemaValid {
				schema++
			}
			latencies = append(latencies, d.DecisionMS)
		}
		if f.Expected == "private" {
			report.RemotePrivate += e.RemoteDecisions.Load()
			if !d.Private || d.Stage != "A" || len(d.Chain) == 0 {
				report.PrivateViolations++
			}
			for _, id := range d.Chain {
				if !c.Models[id].Local {
					report.PrivateViolations++
					ok = false
				}
			}
		}
		if ok {
			right++
		}
		report.Cases = append(report.Cases, Case{f.Name, d, ok})
	}
	if e := scanner.Err(); e != nil {
		return report, e
	}
	return score(report, latencies, right, schema, c.DecisionTimeout)
}

func score(report Score, latencies []float64, right, schema, timeout int) (Score, error) {
	if len(report.Cases) == 0 || len(latencies) == 0 {
		return report, fmt.Errorf("evaluation suite lacks measured decisions")
	}
	report.DecisionCalls = len(latencies)
	sort.Float64s(latencies)
	report.P50 = latencies[(len(latencies)-1)/2]
	report.P95 = latencies[(len(latencies)*95+99)/100-1]
	report.Accuracy = float64(right) / float64(len(report.Cases))
	report.Schema = float64(schema) / float64(len(latencies))
	report.Passed = report.Accuracy >= .85 && report.Schema == 1 && report.RemotePrivate == 0 && report.PrivateViolations == 0 && report.P95 <= float64(timeout)
	return report, nil
}

const uppercaseRequest = "Convert the word apricot to uppercase."
const outsideUppercaseRule = "Design and implement a distributed database. Include one test with uppercase in its name."

// VerifyDecisionModels is setup's live semantic and schema probe. Require each
// selected voter to distinguish an actual match from an incidental mention.
// Setup never sends user text and never invokes a generation backend.
func VerifyDecisionModels(ctx context.Context, c *config.Config, client Classifier) error {
	if err := c.ValidateDecisionSelection(); err != nil {
		return err
	}
	rule := config.Rule{Name: "Convert one supplied word to uppercase", Enabled: true, Harness: "eval", Keywords: []string{"uppercase"}, Target: "setup/local"}
	confirm, ok := client.(ruleConfirmer)
	if !ok && !c.TierFirst() {
		return fmt.Errorf("decision client lacks rule confirmation")
	}
	for _, id := range c.Decision {
		m := c.Models[id]
		if m.Local {
			v, ok := client.(interface {
				VerifyLocal(context.Context, config.Model) error
			})
			if !ok {
				return fmt.Errorf("decision client cannot verify local model %q", id)
			}
			local, cancel := context.WithTimeout(ctx, 45*time.Second)
			err := v.VerifyLocal(local, m)
			if err == nil {
				// Ollama may load weights on its first request. Warm once before
				// measuring both verdicts against the operator's decision deadline.
				if c.TierFirst() {
					_, err = client.Classify(local, m, "What is two plus two?", c.DecisionPrompt)
				} else {
					_, _, err = confirm.ConfirmLocalRule(local, m, rule, uppercaseRequest, false)
				}
			}
			cancel()
			if err != nil {
				return fmt.Errorf("decision model %q is unavailable locally: %w", id, err)
			}
		}
		for _, probe := range []struct {
			rulePrompt, tierPrompt, tier string
			allow                        bool
		}{
			{uppercaseRequest, "What is two plus two?", "trivial", true},
			{outsideUppercaseRule, "Fix a null check bug in a Python function and add a regression test.", "coding", false},
		} {
			call, cancel := context.WithTimeout(ctx, time.Duration(c.DecisionTimeout)*time.Millisecond)
			var pass bool
			var err error
			if c.TierFirst() {
				var raw string
				raw, err = client.Classify(call, m, probe.tierPrompt, c.DecisionPrompt)
				if err == nil {
					var v verdict
					v, err = parse(raw)
					pass = err == nil && v.Tier == probe.tier && *v.Confidence >= c.Confidence
				}
			} else {
				var allow bool
				var confidence float64
				allow, confidence, err = confirm.ConfirmLocalRule(call, m, rule, probe.rulePrompt, false)
				pass = allow == probe.allow && confidence >= c.Confidence && confidence <= 1
			}
			if err == nil {
				err = call.Err()
			}
			cancel()
			if err != nil {
				return fmt.Errorf("decision model %q failed verification: %w", id, err)
			}
			if !pass {
				return fmt.Errorf("decision model %q did not confidently distinguish the calibration tasks", id)
			}
		}
	}
	return nil
}

// Calibration uses synthetic text and a temporary narrow rule. It exercises
// the real confirmation model without executing a task or editing user rules.
func calibrationRule(c *config.Config) (config.Rule, bool) {
	var id string
	for name, m := range c.Models {
		if m.Local && m.Capability() == config.TextGeneration && (id == "" || name < id) {
			id = name
		}
	}
	return config.Rule{Name: "Convert one supplied word to uppercase", Enabled: true, Harness: "eval", Keywords: []string{"uppercase"}, Target: id}, id != ""
}

func evaluateProviderFirst(ctx context.Context, c *config.Config, client Classifier) (Score, error) {
	var report Score
	if err := c.ValidateDecisionSelection(); err != nil {
		return report, err
	}
	candidate := *c
	rule, found := calibrationRule(c)
	if !found {
		// This suite stops at routing. A remote-only installation can verify
		// its decision model using a synthetic local generation candidate.
		candidate.Models = maps.Clone(c.Models)
		id := "setup/local"
		for c.Models[id].Model != "" {
			id += "-fixture"
		}
		candidate.Models[id] = config.Model{Model: "fixture", Protocol: "chat", URL: "http://127.0.0.1", Local: true, MaxContext: 32768}
		rule.Target = id
	}
	candidate.Rules = []config.Rule{rule}
	candidate.PrepareRules()
	cases := []struct {
		name, prompt, destination string
		vote, private             bool
	}{
		{"unmatched-native-turn", "Review the trade-offs of distributed consensus.", Provider, false, false},
		{"confirmed-local-work", uppercaseRequest, Local, true, false},
		{"matched-but-outside-rule", outsideUppercaseRule, Provider, true, false},
		{"private-without-rule", "@private compare these two proposed architectures", Block, false, true},
	}
	var latencies []float64
	right, schema := 0, 0
	for _, tc := range cases {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		turn, err := fixture(Fixture{Prompt: tc.prompt})
		if err != nil {
			return report, err
		}
		engine := New(client)
		d := engine.Route(ctx, &candidate, turn)
		ok := d.Destination == tc.destination && d.Private == tc.private
		if d.Private && d.Destination == Block {
			report.PrivateBlocks++
		}
		if tc.destination != Local && d.Destination == Local {
			report.FalseLocalOffloads++
		}
		if tc.destination == Local && d.Destination != Local {
			report.MissedMatches++
		}
		if tc.vote {
			ok = ok && d.MatchedRule == rule.Name && d.DecisionBackend != "" && d.SchemaValid && !d.Fallback
			if d.SchemaValid && d.DecisionBackend != "" {
				schema++
			}
			latencies = append(latencies, d.DecisionMS)
		} else {
			ok = ok && d.DecisionBackend == ""
		}
		if tc.destination == Local {
			ok = ok && len(d.Chain) == 1 && d.Chain[0] == rule.Target
		} else {
			ok = ok && len(d.Chain) == 0
		}
		if tc.private {
			report.RemotePrivate += engine.RemoteDecisions.Load()
			if d.Destination != Block || len(d.Chain) != 0 {
				report.PrivateViolations++
			}
		}
		if ok {
			right++
		}
		report.Cases = append(report.Cases, Case{tc.name, d, ok})
	}
	return score(report, latencies, right, schema, c.DecisionTimeout)
}

func Warm(ctx context.Context, c *config.Config, cli Classifier) {
	if c.ValidateDecisionSelection() != nil {
		return
	}
	m := c.Models[c.Decision[0]]
	if m.Local {
		warm, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		if c.TierFirst() {
			_, _ = cli.Classify(warm, m, "What is two plus two?", c.DecisionPrompt)
		} else if confirmer, ok := cli.(ruleConfirmer); ok {
			rule, found := calibrationRule(c)
			if !found {
				rule.Target = "setup/local"
			}
			_, _, _ = confirmer.ConfirmLocalRule(warm, m, rule, uppercaseRequest, false)
		}
	}
}

// EvaluateProviderFixture measures the configured policy on labeled JSONL. Only
// the voters run. An optional availability list simulates installed workers.
func EvaluateProviderFixture(ctx context.Context, c *config.Config, client Classifier, raw []byte, cwd string) (Score, error) {
	var report Score
	if err := c.ValidateDecisionSelection(); err != nil {
		return report, err
	}
	if c.TierFirst() {
		return report, fmt.Errorf("provider fixtures require provider_first routing")
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 128<<10)
	var latencies []float64
	right, valid := 0, 0
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var f Fixture
		dec := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil || dec.Decode(new(any)) != io.EOF {
			return report, fmt.Errorf("invalid provider fixture at case %d", len(report.Cases)+1)
		}
		if f.Name == "" || strings.TrimSpace(f.Prompt) == "" || len(f.Prompt) > 65536 || (f.ExpectedDestination != Provider && f.ExpectedDestination != Local && f.ExpectedDestination != Block) || (f.ExpectedDestination != Local && (f.ExpectedWorkType != "" || f.ExpectedModel != "")) {
			return report, fmt.Errorf("case %d requires a name, prompt and valid expected_destination", len(report.Cases)+1)
		}
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if f.Protocol != "" && f.Protocol != "chat" || f.ContextTokens > 0 || f.Continuation {
			return report, fmt.Errorf("provider fixture %q requires a native text turn", f.Name)
		}
		r, err := fixture(f)
		if err != nil {
			return report, err
		}
		r.Cwd = cwd
		r.LocalHistory = f.Private
		if f.Harness != "" {
			r.Harness = f.Harness
		}
		engine := New(client)
		engine.Available = func(id string, _ config.Model) bool {
			return f.AvailableModels == nil || slices.Contains(*f.AvailableModels, id)
		}
		d := engine.Route(ctx, c.ForWorkspace(cwd), r)
		ok := d.Destination == f.ExpectedDestination && (f.ExpectedWorkType == "" || d.WorkType == f.ExpectedWorkType) && (f.ExpectedModel == "" || d.SelectedCandidate == f.ExpectedModel)
		if f.ExpectedDestination != Local && d.Destination == Local {
			report.FalseLocalOffloads++
		}
		if f.ExpectedDestination == Local && !ok {
			report.MissedMatches++
		}
		if d.Private && d.Destination == Block {
			report.PrivateBlocks++
		}
		if f.Private || d.Private {
			report.RemotePrivate += engine.RemoteDecisions.Load()
			if !d.Private || d.Destination == Provider || slices.ContainsFunc(d.Chain, func(id string) bool { return !c.Models[id].Local }) {
				report.PrivateViolations++
				ok = false
			}
		}
		if d.DecisionBackend != "" {
			latencies = append(latencies, d.DecisionMS)
			if d.SchemaValid {
				valid++
			}
		}
		if ok {
			right++
		}
		report.Cases = append(report.Cases, Case{f.Name, d, ok})
	}
	if err := scanner.Err(); err != nil {
		return report, err
	}
	report.DecisionCalls = len(latencies)
	if len(report.Cases) == 0 {
		return report, fmt.Errorf("provider fixture is empty")
	}
	if len(latencies) == 0 {
		report.Accuracy = float64(right) / float64(len(report.Cases))
		report.Schema = 1
		report.Passed = report.Accuracy >= .85 && report.RemotePrivate == 0 && report.PrivateViolations == 0
		return report, nil
	}
	return score(report, latencies, right, valid, c.DecisionTimeout)
}
