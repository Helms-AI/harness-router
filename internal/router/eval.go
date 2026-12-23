package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/ir"
	"io"
	"io/fs"
	"maps"
	"path"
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
	var latencies []float64
	right, schema := 0, 0
	for _, tc := range calibrationCases {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		turn, err := fixture(Fixture{Prompt: tc.prompt})
		if err != nil {
			return report, err
		}
		engine := New(client)
		d := engine.Route(ctx, &candidate, turn)
		ok := judgeCalibration(tc, d, rule, engine.RemoteDecisions.Load(), &report, &latencies, &schema)
		if ok {
			right++
		}
		report.Cases = append(report.Cases, Case{tc.name, d, ok})
	}
	return score(report, latencies, right, schema, c.DecisionTimeout)
}

type calibrationCase struct {
	name, prompt, destination string
	vote, private             bool
}

// calibrationCases are the router's own cases for calibrationRule. A plugin
// did not write them.
var calibrationCases = []calibrationCase{
	{"unmatched-native-turn", "Review the trade-offs of distributed consensus.", Provider, false, false},
	{"confirmed-local-work", uppercaseRequest, Local, true, false},
	{"matched-but-outside-rule", outsideUppercaseRule, Provider, true, false},
	{"private-without-rule", "@private compare these two proposed architectures", Block, false, true},
}

// judgeCalibration scores one calibration decision d into report. remote is
// the number of remote decision calls made for it.
func judgeCalibration(tc calibrationCase, d Decision, rule config.Rule, remote uint64, report *Score, latencies *[]float64, schema *int) bool {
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
			*schema++
		}
		*latencies = append(*latencies, d.DecisionMS)
	} else {
		ok = ok && d.DecisionBackend == ""
	}
	if tc.destination == Local {
		ok = ok && len(d.Chain) == 1 && d.Chain[0] == rule.Target
	} else {
		ok = ok && len(d.Chain) == 0
	}
	if tc.private {
		report.RemotePrivate += remote
		if d.Destination != Block || len(d.Chain) != 0 {
			report.PrivateViolations++
		}
	}
	return ok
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
		f, err := decodeFixture(scanner.Bytes(), len(report.Cases)+1)
		if err != nil {
			return report, err
		}
		if err := ctx.Err(); err != nil {
			return report, err
		}
		r, err := fixtureTurn(f, cwd)
		if err != nil {
			return report, err
		}
		engine := fixtureEngine(client, f)
		d := engine.Route(ctx, c.ForWorkspace(cwd), r)
		ok := judgeFixture(c, f, d, engine.RemoteDecisions.Load(), &report, &latencies, &valid)
		if ok {
			right++
		}
		report.Cases = append(report.Cases, Case{f.Name, d, ok})
	}
	if err := scanner.Err(); err != nil {
		return report, err
	}
	if len(report.Cases) == 0 {
		return report, fmt.Errorf("provider fixture is empty")
	}
	return scoreFixture(report, latencies, right, valid, c.DecisionTimeout)
}

// decodeFixture decodes and checks the provider fixture case on line, the
// nth case.
func decodeFixture(line []byte, n int) (Fixture, error) {
	var f Fixture
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil || dec.Decode(new(any)) != io.EOF {
		return f, fmt.Errorf("invalid provider fixture at case %d", n)
	}
	if f.Name == "" || strings.TrimSpace(f.Prompt) == "" || len(f.Prompt) > 65536 || (f.ExpectedDestination != Provider && f.ExpectedDestination != Local && f.ExpectedDestination != Block) || (f.ExpectedDestination != Local && (f.ExpectedWorkType != "" || f.ExpectedModel != "")) {
		return f, fmt.Errorf("case %d requires a name, prompt and valid expected_destination", n)
	}
	return f, nil
}

// fixtureTurn builds the native text turn of provider fixture case f.
func fixtureTurn(f Fixture, cwd string) (*ir.Request, error) {
	if f.Protocol != "" && f.Protocol != "chat" || f.ContextTokens > 0 || f.Continuation {
		return nil, fmt.Errorf("provider fixture %q requires a native text turn", f.Name)
	}
	r, err := fixture(f)
	if err != nil {
		return nil, err
	}
	r.Cwd = cwd
	r.LocalHistory = f.Private
	if f.Harness != "" {
		r.Harness = f.Harness
	}
	return r, nil
}

// fixtureEngine returns the engine for provider fixture case f.
func fixtureEngine(client Classifier, f Fixture) *Engine {
	engine := New(client)
	// Simulated installs: every admitted worker counts as ready, and
	// available_models restricts the candidates of every capability.
	engine.Admitters = Admitters(func(string) bool { return true })
	engine.available = func(id string) bool {
		return f.AvailableModels == nil || slices.Contains(*f.AvailableModels, id)
	}
	return engine
}

// judgeFixture scores decision d for provider fixture case f into report.
// remote is the number of remote decision calls made for it.
func judgeFixture(c *config.Config, f Fixture, d Decision, remote uint64, report *Score, latencies *[]float64, valid *int) bool {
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
		report.RemotePrivate += remote
		if !d.Private || d.Destination == Provider || slices.ContainsFunc(d.Chain, func(id string) bool { return !c.Models[id].Local }) {
			report.PrivateViolations++
			ok = false
		}
	}
	if d.DecisionBackend != "" {
		*latencies = append(*latencies, d.DecisionMS)
		if d.SchemaValid {
			*valid++
		}
	}
	return ok
}

// scoreFixture completes a provider fixture report with at least one case.
func scoreFixture(report Score, latencies []float64, right, valid, timeout int) (Score, error) {
	report.DecisionCalls = len(latencies)
	if len(latencies) == 0 {
		report.Accuracy = float64(right) / float64(len(report.Cases))
		report.Schema = 1
		report.Passed = report.Accuracy >= .85 && report.RemotePrivate == 0 && report.PrivateViolations == 0
		return report, nil
	}
	return score(report, latencies, right, valid, timeout)
}

// PluginEval is the scorecard of one plugin voter. It has one section per
// kind of case, because only calibration and the user fixture hold cases
// the plugin did not write.
type PluginEval struct {
	Voter string `json:"voter"`
	// Sets holds the plugin's own evaluation sets, eval/*.jsonl.
	Sets EvalSection `json:"plugin_sets"`
	// Calibration holds the router's calibration cases (calibrationRule).
	Calibration EvalSection `json:"calibration"`
	// User holds the user's fixture.
	User EvalSection `json:"user_fixture"`
}

// EvalSection is one kind of case. Ran is false, and Note says why, when
// there were no cases of that kind.
type EvalSection struct {
	Ran   bool   `json:"ran"`
	Note  string `json:"note,omitempty"`
	Score *Score `json:"score,omitempty"`
}

// maxEvalSet is the largest evaluation set read, in bytes.
const maxEvalSet = 4 << 20

// EvaluatePlugin scores plugin voter v as the only voter: on its own sets
// in sets (eval/<work-type>.jsonl and eval/rules.jsonl, in the Fixture
// format), on the router's calibration cases, and on the user's fixture
// when it is not empty. Configured decision models and other plugin
// voters take no part. A case that is private, or local-only for a work
// type, is never sent to a voter that is not internal and local: it counts
// as blocked as expected.
func EvaluatePlugin(ctx context.Context, c *config.Config, v PluginVoter, sets fs.FS, userFixture []byte, cwd string) (PluginEval, error) {
	out := PluginEval{Voter: v.ID}
	if c.TierFirst() {
		return out, fmt.Errorf("plugin evaluation requires provider_first routing")
	}
	var raw [][]byte
	var names []string
	if sets != nil {
		var err error
		if names, raw, err = readEvalSets(sets); err != nil {
			return out, err
		}
	}
	if len(raw) == 0 {
		out.Sets.Note = "the plugin has no evaluation sets"
	} else {
		report, err := evaluatePluginFixtures(ctx, c, v, names, raw, cwd)
		if err != nil {
			return out, err
		}
		out.Sets = EvalSection{Ran: true, Score: &report}
	}
	if rule, found := calibrationRule(c); !found {
		out.Calibration.Note = "no calibration rule is configured: it needs a local text-generation model"
	} else {
		report, err := evaluatePluginCalibration(ctx, c, v, rule)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.Calibration = EvalSection{Ran: true, Score: &report}
		if err != nil {
			out.Calibration.Note = err.Error()
		}
	}
	if len(bytes.TrimSpace(userFixture)) == 0 {
		out.User.Note = "no user fixture was given"
	} else {
		report, err := evaluatePluginFixtures(ctx, c, v, []string{"fixture"}, [][]byte{userFixture}, cwd)
		if err != nil {
			return out, err
		}
		out.User = EvalSection{Ran: true, Score: &report}
	}
	return out, nil
}

// readEvalSets reads every evaluation set in sets: each eval/*.jsonl file,
// sorted by name. A symlink in eval/, or an eval directory that is one, is
// refused.
func readEvalSets(sets fs.FS) (names []string, raw [][]byte, err error) {
	mode, err := entryMode(sets, "eval")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if mode&fs.ModeSymlink != 0 || !mode.IsDir() {
		return nil, nil, fmt.Errorf("evaluation sets: eval is not a directory")
	}
	entries, err := fs.ReadDir(sets, "eval")
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("evaluation set %q is a symlink", "eval/"+entry.Name())
		}
		if entry.IsDir() || path.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		b, err := readEvalSet(sets, "eval/"+entry.Name())
		if err != nil {
			return nil, nil, err
		}
		names = append(names, strings.TrimSuffix(entry.Name(), ".jsonl"))
		raw = append(raw, b)
	}
	return names, raw, nil
}

// readEvalSet reads the evaluation set name, which must be eval/<set>.jsonl.
// Neither eval nor the set may be a symlink: a plugin reads only its own
// package.
func readEvalSet(sets fs.FS, name string) ([]byte, error) {
	dir, file := path.Split(name)
	if !fs.ValidPath(name) || dir != "eval/" || path.Ext(file) != ".jsonl" || file == ".jsonl" {
		return nil, fmt.Errorf("evaluation set %q is not eval/<set>.jsonl", name)
	}
	for _, p := range []string{"eval", name} {
		mode, err := entryMode(sets, p)
		if err != nil {
			return nil, err
		}
		if mode&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("evaluation set %q: %s is a symlink", name, p)
		}
	}
	f, err := sets.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("evaluation set %q is not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxEvalSet+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxEvalSet {
		return nil, fmt.Errorf("evaluation set %q is larger than %d bytes", name, maxEvalSet)
	}
	return b, nil
}

// entryMode returns the type of name as its directory lists it, without
// following a symlink.
func entryMode(fsys fs.FS, name string) (fs.FileMode, error) {
	entries, err := fs.ReadDir(fsys, path.Dir(name))
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if entry.Name() == path.Base(name) {
			return entry.Type(), nil
		}
	}
	return 0, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrNotExist}
}

// evaluatePluginFixtures scores v on the provider fixtures raw, one per
// name. A case name is prefixed with its set's name.
func evaluatePluginFixtures(ctx context.Context, c *config.Config, v PluginVoter, names []string, raw [][]byte, cwd string) (Score, error) {
	var report Score
	var latencies []float64
	right, valid := 0, 0
	for i, set := range raw {
		scanner := bufio.NewScanner(bytes.NewReader(set))
		scanner.Buffer(make([]byte, 4096), 128<<10)
		n := 0
		for scanner.Scan() {
			if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
				continue
			}
			n++
			f, err := decodeFixture(scanner.Bytes(), n)
			if err != nil {
				return report, fmt.Errorf("%s: %w", names[i], err)
			}
			if err := ctx.Err(); err != nil {
				return report, err
			}
			r, err := fixtureTurn(f, cwd)
			if err != nil {
				return report, fmt.Errorf("%s: %w", names[i], err)
			}
			name := names[i] + "/" + f.Name
			d, blocked, remote := decidePlugin(ctx, c.ForWorkspace(cwd), fixtureEngine(nil, f), v, r, f.Private)
			if blocked {
				report.PrivateBlocks++
				right++
				report.Cases = append(report.Cases, Case{name, d, true})
				continue
			}
			ok := judgeFixture(c, f, d, remote, &report, &latencies, &valid)
			if ok {
				right++
			}
			report.Cases = append(report.Cases, Case{name, d, ok})
		}
		if err := scanner.Err(); err != nil {
			return report, fmt.Errorf("%s: %w", names[i], err)
		}
	}
	if len(report.Cases) == 0 {
		return report, fmt.Errorf("evaluation set is empty")
	}
	return scoreFixture(report, latencies, right, valid, c.DecisionTimeout)
}

// evaluatePluginCalibration scores v on the calibration cases with rule as
// the only rule.
func evaluatePluginCalibration(ctx context.Context, c *config.Config, v PluginVoter, rule config.Rule) (Score, error) {
	var report Score
	candidate := *c
	candidate.Rules = []config.Rule{rule}
	candidate.PrepareRules()
	var latencies []float64
	right, schema := 0, 0
	for _, tc := range calibrationCases {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		turn, err := fixture(Fixture{Prompt: tc.prompt})
		if err != nil {
			return report, err
		}
		d, blocked, remote := decidePlugin(ctx, &candidate, New(nil), v, turn, false)
		if blocked {
			report.PrivateBlocks++
			right++
			report.Cases = append(report.Cases, Case{tc.name, d, true})
			continue
		}
		ok := judgeCalibration(tc, d, rule, remote, &report, &latencies, &schema)
		if ok {
			right++
		}
		report.Cases = append(report.Cases, Case{tc.name, d, ok})
	}
	return score(report, latencies, right, schema, c.DecisionTimeout)
}

// decidePlugin decides turn r with v as the only voter. The engine e runs
// the deterministic stage only (a preview, which calls no voter); v is then
// called directly, so no configured or registered voter takes part, and
// its verdict gets the kernel's checks (acceptVerdict). blocked reports a
// private or local-only case that v did not receive because it is not an
// internal local voter. remote counts the remote decision calls made.
func decidePlugin(ctx context.Context, c *config.Config, e *Engine, v PluginVoter, r *ir.Request, private bool) (d Decision, blocked bool, remote uint64) {
	start := time.Now()
	local := v.Internal && v.Local
	d = e.route(ctx, c, r, true)
	if d.Destination != Pending {
		return d, false, 0
	}
	if (private || d.Private) && !local {
		return withheld(d, "Private case not sent to a third-party voter"), true, 0
	}
	deadline := start.Add(time.Duration(c.DecisionTimeout) * time.Millisecond)
	if outer, ok := ctx.Deadline(); ok && outer.Before(deadline) {
		deadline = outer
	}
	call, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	defer func() { d.DecisionMS = float64(time.Since(start).Nanoseconds()) / 1e6 }()
	rule := workRule(c, r)
	if rule != nil && c.WorkType(rule.Target) == nil {
		return decidePluginRule(call, c, v, local, r, *rule, d)
	}
	types := c.WorkTypes
	if rule != nil {
		types = []config.WorkType{*c.WorkType(rule.Target)}
	}
	// The preview's eligible models are the candidates left after the
	// admitters and availability: keep each work type's candidates among
	// them, in order.
	var eligible []config.WorkType
	for _, w := range types {
		if !w.Enabled {
			continue
		}
		w.Candidates = slices.DeleteFunc(slices.Clone(w.Candidates), func(cand config.WorkCandidate) bool {
			return !slices.Contains(d.EligibleModels, cand.Model)
		})
		if len(w.Candidates) > 0 {
			eligible = append(eligible, w)
		}
	}
	d.Destination, d.Reason, d.Fallback = Provider, "Work type decision unavailable", true
	if d.Private {
		d.Destination = Block
	}
	localOnly := LocalOnly(d.Private, eligible, func(text string) bool { return e.scanText(ctx, text, r.Cwd, r.Harness) })
	if localOnly && !local {
		return withheld(d, "Local-only case not sent to a third-party voter"), true, 0
	}
	if v.ScoreWorkTypes == nil || len(eligible) == 0 || call.Err() != nil {
		return d, false, 0
	}
	d.DecisionBackend = v.ID
	if !local {
		remote = 1
	}
	scores, err := v.ScoreWorkTypes(call, eligible, r.Prompt, localOnly)
	if err != nil || call.Err() != nil {
		return d, false, remote
	}
	best, maxP := -1, -1.0
	runner := WorkScore{Score: -1}
	for j, w := range eligible {
		p, ok := scores.Matches[w.ID]
		if !ok || !validConfidence(p) {
			return d, false, remote
		}
		if p > maxP {
			if best >= 0 {
				runner = WorkScore{eligible[best].ID, maxP}
			}
			best, maxP = j, p
		} else if p > runner.Score {
			runner = WorkScore{w.ID, p}
		}
	}
	matched, confidence := maxP > .5, maxP
	if !matched {
		confidence = 1 - maxP
	}
	check := acceptVerdict(c, scoreWorkTypes, r.Prompt, matched, confidence)
	if check == verdictInvalid {
		return d, false, remote
	}
	d.SchemaValid, d.Confidence = true, confidence
	d.LeadingScores = []WorkScore{{eligible[best].ID, maxP}}
	if runner.Score >= 0 {
		d.LeadingScores = append(d.LeadingScores, runner)
	}
	switch {
	case check == verdictLow && !matched:
	case !matched:
		d.Reason, d.Fallback = "No work type matched", false
	case check == verdictLow:
		d.Reason = "Work type confidence below threshold"
	case runner.Score >= 0 && maxP-runner.Score+1e-12 < c.WorkTypeMargin:
		d.Reason = "Competing work type scores are within the configured margin"
	default:
		w := eligible[best]
		preferred, bestPref := -1, 0.0
		for j, cand := range w.Candidates {
			if p := scores.Preferences[w.ID][cand.Model]; cand.Preference != "" && p > .5 && p >= c.Confidence && p <= 1 && p > bestPref {
				preferred, bestPref = j, p
			}
		}
		d.WorkType, d.Tier, d.Capability, d.Destination, d.Fallback = w.ID, w.ID, w.Capability, Local, false
		d.Chain, d.EligibleModels = nil, nil
		d.Reason = "Work type matched; ordered candidate selected"
		if preferred >= 0 {
			d.Chain = append(d.Chain, w.Candidates[preferred].Model)
			d.Reason = "Work type matched; candidate preference matched"
		}
		for j, cand := range w.Candidates {
			d.EligibleModels = append(d.EligibleModels, cand.Model)
			if j != preferred {
				d.Chain = append(d.Chain, cand.Model)
			}
		}
		d.SelectedCandidate = d.Chain[0]
	}
	return d, false, remote
}

// decidePluginRule asks v to confirm matched rule for turn r, as the live
// rule path does; d is the preview decision.
func decidePluginRule(ctx context.Context, c *config.Config, v PluginVoter, local bool, r *ir.Request, rule config.Rule, d Decision) (Decision, bool, uint64) {
	chain := d.EligibleModels
	d.Fallback = true
	d.Destination, d.Tier, d.Reason = Provider, Provider, "Local routing was not confirmed"
	if d.Private {
		d.Destination, d.Tier, d.Reason = Block, "private", "Private request needs an approved local rule"
	}
	if v.ConfirmRule == nil || ctx.Err() != nil {
		return d, false, 0
	}
	var remote uint64
	if !local {
		remote = 1
	}
	d.DecisionBackend = v.ID
	allow, confidence, err := v.ConfirmRule(ctx, rule, r.Prompt, d.Private)
	if err != nil || ctx.Err() != nil {
		return d, false, remote
	}
	check := acceptVerdict(c, confirmRule, r.Prompt, allow, confidence)
	if check == verdictInvalid {
		return d, false, remote
	}
	d.Confidence, d.SchemaValid = confidence, true
	if check == verdictLow {
		return d, false, remote
	}
	d.Fallback = false
	switch {
	case allow:
		d.Destination, d.Tier, d.Chain, d.Reason = Local, rule.Target, chain, "Decision model approved local rule"
		d.SelectedCandidate, d.Capability = chain[0], config.TextGeneration
	case d.Private:
		d.Reason = "Decision model declined private local execution"
	default:
		d.Reason = "Decision model deferred to the calling harness provider"
	}
	return d, false, remote
}

// withheld is preview decision d for a case not sent to the voter: blocked
// when private, otherwise left with the calling provider, as the live
// router does when no voter may see it.
func withheld(d Decision, reason string) Decision {
	d.Destination, d.Stage, d.Reason, d.Chain, d.Fallback = Provider, "A", reason, []string{}, true
	if d.Private {
		d.Destination, d.Tier = Block, "private"
	}
	return d
}
