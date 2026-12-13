package router

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type workVote func(context.Context, config.Model, []config.WorkType, string, bool) (config.WorkScores, error)

func (f workVote) Classify(context.Context, config.Model, string, string) (string, error) {
	panic("legacy classifier invoked")
}
func (f workVote) ScoreWorkTypes(ctx context.Context, m config.Model, t []config.WorkType, p string, private bool) (config.WorkScores, error) {
	return f(ctx, m, t, p, private)
}

func workFixture() *config.Config {
	c := nativeConfig()
	c.Models["first"] = config.Model{Model: "alpha", Protocol: "ollama", URL: "http://127.0.0.1:11434", MaxContext: 32768, Local: true}
	c.Models["second"] = config.Model{Model: "beta", Protocol: "ollama", URL: "http://127.0.0.1:11434", MaxContext: 32768, Local: true}
	c.WorkTypes = []config.WorkType{{ID: "translate", Name: "Translate", Description: "Translate one sentence.", Enabled: true, Capability: config.TextGeneration, PositiveExamples: []string{"Translate hello into German."}, NegativeExamples: []string{"Review source code."}, Candidates: []config.WorkCandidate{{Model: "first"}, {Model: "second", Preference: "Translate poetry."}}}}
	return c
}
func TestWorkTypePreferenceUsesTypedWireAndEligibleFallback(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.Error(w, "bad route", 400)
			return
		}
		var request struct {
			Model     string
			State     struct{ Request string }
			Questions map[string]struct {
				Type, Instructions string
				Criteria           map[string]string
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != "voter" || len(request.Questions) != 2 {
			t.Errorf("invalid batch, %v", err)
			http.Error(w, "bad request", 400)
			return
		}
		task, pref := request.Questions["work_0"], request.Questions["preference_0_1"]
		if task.Type != "noul" || pref.Type != "noul" || !strings.Contains(task.Criteria["true"], "Translate hello into German.") || !strings.Contains(task.Criteria["false"], "Review source code.") || pref.Criteria["true"] != "Translate poetry." {
			t.Error("lost configured work criteria")
		}
		prob := .01
		if strings.Contains(request.State.Request, "poem") {
			prob = .96
		}
		fmt.Fprintf(w, `{"answers":{"work_0":{"type":"noul","noul":0.99},"preference_0_1":{"type":"noul","noul":%g}}}`, prob)
	}))
	defer model.Close()
	c := workFixture()
	c.Models["decision/test"] = config.Model{URL: model.URL, Model: "voter", Protocol: "systemone"}
	e := New(egress.New())
	for _, tc := range []struct {
		prompt, selected string
		chain            []string
	}{{"Translate my poem", "second", []string{"second", "first"}}, {"Translate a sentence", "first", []string{"first", "second"}}} {
		d := e.Route(context.Background(), c, newTurn(t, tc.prompt))
		if d.Destination != Local || d.WorkType != "translate" || d.Capability != config.TextGeneration || d.SelectedCandidate != tc.selected || !slices.Equal(d.Chain, tc.chain) || !slices.Equal(d.EligibleModels, []string{"first", "second"}) || strings.Contains(d.MetadataReason(), tc.prompt) {
			t.Fatal("dynamic selection", d)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("queries were not batched")
	}
}

func TestImageWorkTypesRejectUnsupportedAndMetaTasksBeforeVoting(t *testing.T) {
	c := nativeConfig()
	c.Models[config.MingModelID] = config.MingModel()
	c.WorkTypes = []config.WorkType{{ID: "art", Name: "Art", Description: "Create an illustration", Capability: config.ImageGeneration, Enabled: true, Candidates: []config.WorkCandidate{{Model: config.MingModelID}}}}
	n := 0
	e := New(workVote(func(_ context.Context, _ config.Model, w []config.WorkType, _ string, _ bool) (config.WorkScores, error) {
		n++
		return config.WorkScores{Matches: map[string]float64{w[0].ID: .98}}, nil
	}))
	e.Available = func(_ string, _ config.Model) bool { return true }
	for _, prompt := range []string{"Write me a prompt to generate an image of a snowy cabin.", "Give me code to draw a fox.", "Explain how to create a poster.", "Implement a plotting library.", "Please draw a landscape-format poster in 16:9.", "Edit this image to make a poster.", "Draw a fox at 512x512.", "Render a fox with width 768.", "Generate an image with a transparent background.", "Draw a fox as an SVG.", "Make me three separate posters.", "Draw a fox at 2048x1024.", "Make a poster in Photoshop; use Photoshop to edit this file.", "Draw a fox at 1024x1024 then upscale to 2048x2048."} {
		if d := e.Route(context.Background(), c, newTurn(t, prompt)); d.Destination != Provider || n != 0 {
			t.Fatalf("%q invoked a voter: %+v", prompt, d)
		}
	}
	for _, tc := range []struct {
		prompt string
		size   int
	}{{"Draw a fox.", 1024}, {"Generate an image of a snowy cabin.", 1024}, {"Make me a logo.", 1024}, {"Paint a blue fox at 2048×2048.", 2048}, {"Illustrate a children's story.", 1024}} {
		d := e.Route(context.Background(), c, newTurn(t, tc.prompt))
		if d.Destination != Local || d.SelectedCandidate != config.MingModelID || d.ImageSize != tc.size {
			t.Fatalf("%q: %+v", tc.prompt, d)
		}
	}
	prev := n
	e.Available = func(string, config.Model) bool { return false }
	if d := e.Route(context.Background(), c, newTurn(t, "Draw a fox.")); d.Destination != Provider || n != prev {
		t.Fatal("unavailable worker routed or triggered evaluation")
	}
	if d := e.Route(context.Background(), c, newTurn(t, "@private Draw a fox.")); d.Destination != Block || n != prev {
		t.Fatal("private request fell through")
	}
}

func TestWorkTypePrivacyAndDecisionDeadline(t *testing.T) {
	c := workFixture()
	c.Models["remote"] = config.Model{Model: "remote", Protocol: "systemone", URL: "https://offline.invalid"}
	c.Decision = []string{"remote", "decision/test"}
	c.DecisionTimeout = 35
	calls := 0
	e := New(workVote(func(ctx context.Context, m config.Model, _ []config.WorkType, _ string, private bool) (config.WorkScores, error) {
		calls++
		if !m.Local || !private {
			t.Fatal("private text sent to a remote voter")
		}
		<-ctx.Done()
		return config.WorkScores{}, ctx.Err()
	}))
	started := time.Now()
	d := e.Route(context.Background(), c, newTurn(t, "@private Translate my poem."))
	if d.Destination != Block || !d.Private || calls != 1 || time.Since(started) > time.Second {
		t.Fatal("private vote timeout", d)
	}
	c.Decision = []string{"remote"}
	if d = e.Route(context.Background(), c, newTurn(t, "@local Translate this.")); d.Destination != Block || calls != 1 {
		t.Fatal("private request escaped to remote voter", d)
	}
	c.WorkTypes[0].PositiveExamples = []string{"api_key = example-secret-123456"}
	if d = e.Route(context.Background(), c, newTurn(t, "Translate my poem.")); d.Destination != Provider || calls != 1 {
		t.Fatal("private example escaped to remote voter", d)
	}
}
