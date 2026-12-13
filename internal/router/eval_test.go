package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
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
