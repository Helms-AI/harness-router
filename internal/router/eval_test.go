package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/egress"
)

func TestProviderFirstCalibrationExercisesTheDecisionWire(t *testing.T) {
	for _, tc := range []struct {
		name          string
		alwaysApprove bool
	}{
		{"approve and defer", false},
		{"always approves", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var votes atomic.Int32
			modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					State     struct{ Request string }
					Questions map[string]struct{ Type string }
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || r.URL.Path != "/v1/systemone" || request.Questions["confirm_local_rule"].Type != "noul" {
					t.Errorf("unexpected confirmation request: %v", err)
					http.Error(w, "unexpected request", 400)
					return
				}
				votes.Add(1)
				prompt := request.State.Request
				if strings.Contains(prompt, "@private") || strings.Contains(prompt, "trade-offs of distributed consensus") {
					t.Error("deterministic case contacted decision model")
				}
				probability := 0.01
				if tc.alwaysApprove || strings.Contains(prompt, uppercaseRequest) {
					probability = 0.99
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{"confirm_local_rule": map[string]any{"type": "noul", "noul": probability}}})
			}))
			defer modelServer.Close()
			c := config.Defaults()
			c.Rules = []config.Rule{{Name: "User rule", Enabled: true, Harness: "user", Target: "default"}}
			c.Models["confirmation"] = config.Model{URL: modelServer.URL, Model: "vote", Protocol: "systemone", MaxContext: 4096}
			c.Decision = []string{"confirmation"}
			report, err := Evaluate(context.Background(), c, egress.New(), nil)
			if err != nil || report.Passed == tc.alwaysApprove || report.Schema != 1 || report.RemotePrivate != 0 || report.PrivateViolations != 0 || votes.Load() != 2 {
				t.Errorf("score=%+v votes=%d error=%v", report, votes.Load(), err)
			}
			if len(c.Rules) != 1 || c.Rules[0].Name != "User rule" {
				t.Error("calibration mutated operator rules")
			}
		})
	}
}

func TestProviderFirstCalibrationNeedsDecisionAndLocalModel(t *testing.T) {
	c := config.Defaults()
	c.Decision = nil
	if score, err := Evaluate(context.Background(), c, nil, nil); err == nil || score.Passed {
		t.Fatal("uncalibrated policy passed")
	}
}

type setupVoters struct {
	Classifier
	consulted []string
	reject    string
}

func (v *setupVoters) ConfirmLocalRule(_ context.Context, model config.Model, _ config.Rule, prompt string, _ bool) (bool, float64, error) {
	v.consulted = append(v.consulted, model.Model)
	return prompt == uppercaseRequest && model.Model != v.reject, 1, nil
}

func TestDecisionSetupVerifiesEverySelectedVoter(t *testing.T) {
	c := config.Defaults()
	c.Decision = []string{"first", "second"}
	for _, id := range c.Decision {
		c.Models[id] = config.Model{Model: id, Protocol: "systemone"}
	}
	v := &setupVoters{}
	if err := VerifyDecisionModels(context.Background(), c, v); err != nil || !slices.Equal(v.consulted, []string{"first", "first", "second", "second"}) {
		t.Fatal("verification did not exercise both verdicts for each selected model", err, v.consulted)
	}
	v = &setupVoters{reject: "second"}
	if err := VerifyDecisionModels(context.Background(), c, v); err == nil || !slices.Equal(v.consulted, []string{"first", "first", "second"}) {
		t.Fatal("a failing secondary voter was accepted", err, v.consulted)
	}
}

// recordingVoter is a third-party plugin voter that records every prompt and
// work-type description it receives. It approves the calibration request.
type recordingVoter struct {
	mu   sync.Mutex
	seen []string
}

func (v *recordingVoter) record(text ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.seen = append(v.seen, text...)
}

func (v *recordingVoter) voter() PluginVoter {
	return PluginVoter{
		ID: "recorder",
		ConfirmRule: func(_ context.Context, _ config.Rule, prompt string, _ bool) (bool, float64, error) {
			v.record(prompt)
			return strings.Contains(prompt, uppercaseRequest), .99, nil
		},
		ScoreWorkTypes: func(_ context.Context, types []config.WorkType, prompt string, _ bool) (config.WorkScores, error) {
			v.record(prompt)
			scores := config.WorkScores{Matches: map[string]float64{}}
			for _, w := range types {
				v.record(w.Description)
				scores.Matches[w.ID] = .01
			}
			return scores, nil
		},
	}
}

func TestPluginEvalRunsCalibration(t *testing.T) {
	v := &recordingVoter{}
	c := config.Defaults()
	c.DecisionTimeout = 60000 // a slow machine must not fail calibration
	report, err := EvaluatePlugin(context.Background(), c, v.voter(), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !report.Calibration.Ran || report.Calibration.Score == nil || len(report.Calibration.Score.Cases) != len(calibrationCases) || !report.Calibration.Score.Passed {
		t.Fatalf("calibration section = %+v", report.Calibration)
	}
	if report.Sets.Ran || report.Sets.Note == "" || report.User.Ran {
		t.Fatalf("sets = %+v, user = %+v", report.Sets, report.User)
	}
	if report.Voter != "recorder" {
		t.Fatalf("voter = %q", report.Voter)
	}
	// A registered plugin voter never takes part in another voter's
	// evaluation.
	other := 0
	restore := SetPluginVoters([]PluginVoter{{ID: "other", ConfirmRule: func(context.Context, config.Rule, string, bool) (bool, float64, error) {
		other++
		return true, 1, nil
	}}})
	defer restore()
	if _, err := EvaluatePlugin(context.Background(), c, PluginVoter{ID: "silent"}, nil, nil, ""); err != nil || other != 0 {
		t.Fatalf("other registered voter consulted %d times: %v", other, err)
	}

	// With no calibration rule, the section says so.
	report, err = EvaluatePlugin(context.Background(), config.Unconfigured(), v.voter(), nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if report.Calibration.Ran || report.Calibration.Note == "" {
		t.Fatalf("unconfigured calibration section = %+v", report.Calibration)
	}
}

func TestPluginEvalNeverSendsPrivate(t *testing.T) {
	const marker = "zebra"
	c := config.Defaults()
	c.DecisionTimeout = 60000 // a slow machine must still consult the voter
	local := "ollama/qwen2.5:1.5b"
	c.Rules = []config.Rule{{Name: "Uppercase", Enabled: true, Harness: "eval", Keywords: []string{"uppercase"}, Target: local}}
	c.WorkTypes = []config.WorkType{{ID: "keyed", Name: "Keyed", Description: "Uses api_key = abcdef123456 " + marker, Capability: config.TextGeneration, Enabled: true, Candidates: []config.WorkCandidate{{Model: local}}}}
	c.PrepareRules()
	user := strings.Join([]string{
		`{"name":"marked-private","prompt":"` + marker + ` uppercase this","harness":"eval","private":true,"expected_destination":"block"}`,
		`{"name":"inline-private","prompt":"@private ` + marker + ` uppercase this","harness":"eval","expected_destination":"block"}`,
		`{"name":"secret","prompt":"` + marker + ` uppercase api_key = sk-abcdefghijklmnop1234","harness":"eval","expected_destination":"block"}`,
		`{"name":"local-only-work-type","prompt":"` + marker + ` describe a sunset","harness":"other","expected_destination":"provider"}`,
	}, "\n")
	sets := fstest.MapFS{"eval/rules.jsonl": {Data: []byte(`{"name":"own-private","prompt":"` + marker + ` uppercase it","harness":"eval","private":true,"expected_destination":"block"}`)}}
	v := &recordingVoter{}
	report, err := EvaluatePlugin(context.Background(), c, v.voter(), sets, []byte(user), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range v.seen {
		if strings.Contains(text, marker) || strings.Contains(text, "@private") {
			t.Fatalf("a private case reached the voter: %q", text)
		}
	}
	if len(v.seen) == 0 {
		t.Fatal("the voter was never consulted, so the test proves nothing")
	}
	for _, s := range []EvalSection{report.Sets, report.Calibration, report.User} {
		if !s.Ran || s.Score == nil || s.Score.RemotePrivate != 0 || s.Score.PrivateViolations != 0 {
			t.Fatalf("section = %+v", s)
		}
	}
	if report.User.Score.PrivateBlocks != 4 || report.Sets.Score.PrivateBlocks != 1 {
		t.Fatalf("blocked user=%d sets=%d", report.User.Score.PrivateBlocks, report.Sets.Score.PrivateBlocks)
	}
	for _, k := range report.User.Score.Cases {
		if !k.Correct {
			t.Errorf("case %s was not counted as blocked as expected: %+v", k.Name, k.Decision)
		}
	}
}

func TestPluginEvalRefusesEscape(t *testing.T) {
	for _, name := range []string{"../rules.jsonl", "eval/../rules.jsonl", "rules.jsonl", "eval/sub/rules.jsonl", "/eval/rules.jsonl", "eval/rules.txt", "eval/./rules.jsonl"} {
		if _, err := readEvalSet(fstest.MapFS{"rules.jsonl": {}, "eval/sub/rules.jsonl": {}, "eval/rules.txt": {}}, name); err == nil {
			t.Errorf("set path %q was accepted", name)
		}
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "rules.jsonl"), []byte(`{"name":"x","prompt":"x","expected_destination":"provider"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "eval"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "rules.jsonl"), filepath.Join(root, "eval", "rules.jsonl")); err != nil {
		t.Fatal(err)
	}
	v := &recordingVoter{}
	if _, err := readEvalSet(os.DirFS(root), "eval/rules.jsonl"); err == nil {
		t.Error("a symlinked set was accepted")
	}
	if _, err := EvaluatePlugin(context.Background(), config.Defaults(), v.voter(), os.DirFS(root), nil, ""); err == nil {
		t.Error("evaluation accepted a symlinked set")
	}
	// A symlinked eval directory is refused too.
	linked := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(linked, "eval")); err != nil {
		t.Fatal(err)
	}
	if _, err := EvaluatePlugin(context.Background(), config.Defaults(), v.voter(), os.DirFS(linked), nil, ""); err == nil {
		t.Error("evaluation accepted a symlinked eval directory")
	}
	if _, err := readEvalSet(os.DirFS(linked), "eval/rules.jsonl"); err == nil {
		t.Error("a set under a symlinked eval directory was accepted")
	}
	if len(v.seen) != 0 {
		t.Errorf("a refused set reached the voter: %q", v.seen)
	}
}
