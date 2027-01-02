package router

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
)

// shadowRecorder is a shadow voter that records every question it gets
// and reports each call on calls.
type shadowRecorder struct {
	mu      sync.Mutex
	prompts []string
	calls   chan struct{}
}

func newShadowRecorder() *shadowRecorder { return &shadowRecorder{calls: make(chan struct{}, 16)} }

func (s *shadowRecorder) record(prompt string) {
	s.mu.Lock()
	s.prompts = append(s.prompts, prompt)
	s.mu.Unlock()
	s.calls <- struct{}{}
}

func (s *shadowRecorder) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prompts...)
}

func (s *shadowRecorder) voter(id string, scores config.WorkScores) PluginVoter {
	return PluginVoter{
		ID: id,
		ConfirmRule: func(_ context.Context, _ config.Rule, prompt string, _ bool) (bool, float64, error) {
			s.record(prompt)
			return false, 1, nil
		},
		ScoreWorkTypes: func(_ context.Context, _ []config.WorkType, prompt string, _ bool) (config.WorkScores, error) {
			s.record(prompt)
			return scores, nil
		},
	}
}

// waitCall waits for one shadow call.
func waitCall(t *testing.T, calls <-chan struct{}) {
	t.Helper()
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("shadow voter was not called")
	}
}

// waitGoroutines polls until the goroutine count is at most limit.
func waitGoroutines(t *testing.T, limit int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > limit {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines left, want at most %d", runtime.NumGoroutine(), limit)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func matchTranslate(p float64) workVote {
	return workVote(func(context.Context, config.Model, []config.WorkType, string, bool) (config.WorkScores, error) {
		return config.WorkScores{Matches: map[string]float64{"translate": p}}, nil
	})
}

func TestShadowSkipsPrivateAndLocalOnly(t *testing.T) {
	rec := newShadowRecorder()
	var results atomic.Int32
	runner := newShadowRunner([]PluginVoter{rec.voter("shadow", config.WorkScores{Matches: map[string]float64{"translate": .1}})}, func(ShadowResult) { results.Add(1) }, 8, 1)
	defer runner.Close()

	// Control: a non-private turn reaches the shadow voter.
	e := New(matchTranslate(.99))
	e.UseShadow(runner)
	c := workFixture()
	if d := e.Route(context.Background(), c, newTurn(t, "Translate this sentence")); d.Destination != Local {
		t.Fatal(d)
	}
	waitCall(t, rec.calls)

	// A private turn and a turn whose work-type metadata holds a
	// credential never reach it.
	if d := e.Route(context.Background(), c, newTurn(t, "@private Translate this sentence")); !d.Private {
		t.Fatal(d)
	}
	credential := workFixture()
	credential.WorkTypes[0].PositiveExamples = append(credential.WorkTypes[0].PositiveExamples, "api_key: abcdef123456")
	if d := e.Route(context.Background(), credential, newTurn(t, "Translate this other sentence")); d.Destination != Local {
		t.Fatal(d)
	}
	// A private rule confirmation never reaches it either.
	rule := nativeConfig()
	rule.Rules = []config.Rule{{Name: "Sensitive", Enabled: true, Harness: "codex", Target: rule.Tiers["private"][0]}}
	if d := New(nil).Route(context.Background(), rule, newTurn(t, "@private summarize")); !d.Private {
		t.Fatal(d)
	}
	shadowed := New(nil)
	shadowed.UseShadow(runner)
	shadowed.Route(context.Background(), rule, newTurn(t, "@private summarize"))

	// Close drains the queue, so nothing skipped can arrive later.
	runner.Close()
	if got := rec.seen(); len(got) != 1 || got[0] != "Translate this sentence" {
		t.Fatalf("shadow voter saw %q", got)
	}
	if results.Load() != 1 || runner.Drops() != 0 {
		t.Fatalf("results %d, drops %d", results.Load(), runner.Drops())
	}
}

func TestShadowNeverChangesDecision(t *testing.T) {
	const timeout = 20000
	type run struct {
		d      Decision
		calls  int32
		budget []time.Duration
	}
	t.Run("confirm rule", func(t *testing.T) {
		c := nativeConfig()
		c.DecisionTimeout = timeout
		c.Models["decision/second"] = config.Model{Model: "decision2", Protocol: "systemone", Local: true, URL: "http://127.0.0.1", MaxContext: 8192}
		c.Decision = []string{"decision/test", "decision/second"}
		id := c.Tiers["default"][0]
		c.Rules = []config.Rule{{Name: "Rewrite", Enabled: true, Harness: "codex", Keywords: []string{"rewrite"}, Target: id}}
		route := func(runner *ShadowRunner) run {
			var out run
			var mu sync.Mutex
			e := New(confirmFunc(func(ctx context.Context, m config.Model, _ config.Rule, _ string, _ bool) (bool, float64, error) {
				deadline, _ := ctx.Deadline()
				mu.Lock()
				out.calls++
				out.budget = append(out.budget, time.Until(deadline))
				mu.Unlock()
				if m.Model == "decision" {
					return false, 0, errors.New("abstain")
				}
				return true, .9, nil
			}))
			if runner != nil {
				e.UseShadow(runner)
			}
			out.d = e.Route(context.Background(), c, newTurn(t, "rewrite this sentence"))
			out.d.DecisionMS = 0
			return out
		}
		without := route(nil)
		rec := newShadowRecorder()
		var got []ShadowResult
		var mu sync.Mutex
		runner := newShadowRunner([]PluginVoter{rec.voter("disagree", config.WorkScores{})}, func(r ShadowResult) {
			mu.Lock()
			got = append(got, r)
			mu.Unlock()
		}, 8, 1)
		with := route(runner)
		waitCall(t, rec.calls)
		runner.Close()
		compareRuns(t, without.d, with.d, without.calls, with.calls, without.budget, with.budget, timeout)
		if len(got) != 1 || got[0].Agree || !got[0].Live.Local || got[0].Shadow.Local || got[0].Question != "confirm_rule" || got[0].Plugin != "disagree" || got[0].Error != "" {
			t.Fatalf("shadow results %+v", got)
		}
	})
	t.Run("score work types", func(t *testing.T) {
		c := workFixture()
		c.DecisionTimeout = timeout
		c.Models["decision/second"] = config.Model{Model: "decision2", Protocol: "systemone", Local: true, URL: "http://127.0.0.1", MaxContext: 8192}
		c.Decision = []string{"decision/test", "decision/second"}
		route := func(runner *ShadowRunner) run {
			var out run
			var mu sync.Mutex
			e := New(workVote(func(ctx context.Context, m config.Model, _ []config.WorkType, _ string, _ bool) (config.WorkScores, error) {
				deadline, _ := ctx.Deadline()
				mu.Lock()
				out.calls++
				out.budget = append(out.budget, time.Until(deadline))
				mu.Unlock()
				if m.Model == "decision" {
					return config.WorkScores{}, errors.New("abstain")
				}
				return config.WorkScores{Matches: map[string]float64{"translate": .99}}, nil
			}))
			if runner != nil {
				e.UseShadow(runner)
			}
			out.d = e.Route(context.Background(), c, newTurn(t, "Translate this sentence"))
			out.d.DecisionMS = 0
			return out
		}
		without := route(nil)
		rec := newShadowRecorder()
		var got []ShadowResult
		var mu sync.Mutex
		runner := newShadowRunner([]PluginVoter{rec.voter("disagree", config.WorkScores{Matches: map[string]float64{"translate": .01}})}, func(r ShadowResult) {
			mu.Lock()
			got = append(got, r)
			mu.Unlock()
		}, 8, 1)
		with := route(runner)
		waitCall(t, rec.calls)
		runner.Close()
		compareRuns(t, without.d, with.d, without.calls, with.calls, without.budget, with.budget, timeout)
		if len(got) != 1 || got[0].Agree || got[0].Live.WorkType != "translate" || got[0].Shadow.WorkType != "" || got[0].Question != "score_work_types" || got[0].Cwd != "/repo" || got[0].Harness != "codex" {
			t.Fatalf("shadow results %+v", got)
		}
	})
}

// compareRuns checks that a run with a shadow voter equals one without:
// the decision, the live voter calls and each call's share of the budget.
func compareRuns(t *testing.T, without, with Decision, callsWithout, callsWith int32, budgetWithout, budgetWith []time.Duration, timeout int) {
	t.Helper()
	if with.Destination != Local || with.DecisionBackend != "decision/second" {
		t.Fatalf("live decision %+v", with)
	}
	if outcome(with) != outcome(without) || with.DecisionBackend != without.DecisionBackend || with.WorkType != without.WorkType || with.SelectedCandidate != without.SelectedCandidate {
		t.Fatalf("with shadow %+v, without %+v", with, without)
	}
	if callsWith != callsWithout || callsWith != 2 || len(budgetWith) != 2 || len(budgetWithout) != 2 {
		t.Fatalf("live calls %d with shadow, %d without", callsWith, callsWithout)
	}
	// The first voter gets half the budget, the second the rest. Allow
	// scheduling slack, never a shadow share.
	full := time.Duration(timeout) * time.Millisecond
	for i, want := range []time.Duration{full / 2, full} {
		for _, b := range []time.Duration{budgetWith[i], budgetWithout[i]} {
			if b < want*3/4 || b > want {
				t.Fatalf("voter %d budget %v, want about %v", i, b, want)
			}
		}
	}
}

func TestShadowRunsAfterDecision(t *testing.T) {
	baseline := runtime.NumGoroutine()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var finished atomic.Bool
	block := PluginVoter{ID: "slow", ScoreWorkTypes: func(ctx context.Context, _ []config.WorkType, _ string, _ bool) (config.WorkScores, error) {
		defer finished.Store(true)
		started <- struct{}{}
		select {
		case <-ctx.Done():
		case <-release:
		case <-time.After(5 * time.Second):
		}
		return config.WorkScores{}, errors.New("slow")
	}}
	runner := newShadowRunner([]PluginVoter{block}, nil, 8, 2)
	e := New(matchTranslate(.99))
	e.UseShadow(runner)
	c := workFixture()
	c.DecisionTimeout = 20000
	// Route returns while the shadow voter is still blocked.
	if d := e.Route(context.Background(), c, newTurn(t, "Translate this sentence")); d.Destination != Local || finished.Load() {
		t.Fatalf("decision %+v, shadow finished %v", d, finished.Load())
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shadow voter was not called")
	}
	if finished.Load() {
		t.Fatal("shadow voter finished before Close")
	}
	// Close cancels the blocked call and stops the workers.
	runner.Close()
	if !finished.Load() {
		t.Fatal("Close returned before the shadow call ended")
	}
	close(release)
	runner.Close() // safe twice
	waitGoroutines(t, baseline)
	// A closed runner drops new jobs instead of panicking.
	e.Route(context.Background(), c, newTurn(t, "Translate this sentence"))
}

func TestShadowQueueDropsWhenFull(t *testing.T) {
	baseline := runtime.NumGoroutine()
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	block := PluginVoter{ID: "slow", ScoreWorkTypes: func(ctx context.Context, _ []config.WorkType, _ string, _ bool) (config.WorkScores, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
		case <-release:
		}
		return config.WorkScores{}, errors.New("slow")
	}}
	const size, workers = 2, 2
	runner := newShadowRunner([]PluginVoter{block}, nil, size, workers)
	defer runner.Close()
	e := New(matchTranslate(.99))
	e.UseShadow(runner)
	c := workFixture()
	c.DecisionTimeout = 10000
	// Every voter is blocked, so a turn that returns did not wait.
	turn := func() {
		if d := e.Route(context.Background(), c, newTurn(t, "Translate this sentence")); d.Destination != Local {
			t.Fatal(d)
		}
	}
	// Both workers hold a job, then the queue fills.
	for range workers {
		turn()
	}
	for range workers {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not start")
		}
	}
	for range size {
		turn()
	}
	if runner.Drops() != 0 {
		t.Fatalf("drops %d before the queue was full", runner.Drops())
	}
	turn()
	turn()
	if runner.Drops() != 2 {
		t.Fatalf("drops %d, want 2", runner.Drops())
	}
	close(release)
	runner.Close()
	waitGoroutines(t, baseline)
}

func TestShadowOwnDeadline(t *testing.T) {
	const timeout = 20000
	type seen struct {
		err      error
		deadline time.Duration
		ok       bool
	}
	got := make(chan seen, 1)
	release := make(chan struct{})
	voter := PluginVoter{ID: "deadline", ConfirmRule: func(ctx context.Context, _ config.Rule, _ string, _ bool) (bool, float64, error) {
		<-release
		deadline, ok := ctx.Deadline()
		got <- seen{ctx.Err(), time.Until(deadline), ok}
		return false, 1, nil
	}}
	runner := newShadowRunner([]PluginVoter{voter}, nil, 8, 1)
	defer runner.Close()
	c := nativeConfig()
	c.DecisionTimeout = timeout
	id := c.Tiers["default"][0]
	c.Rules = []config.Rule{{Name: "Rewrite", Enabled: true, Harness: "codex", Keywords: []string{"rewrite"}, Target: id}}
	e := New(confirmFunc(func(context.Context, config.Model, config.Rule, string, bool) (bool, float64, error) {
		return true, .9, nil
	}))
	e.UseShadow(runner)
	// The request's context ends, with a short deadline, before the
	// shadow voter looks at its own.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	e.Route(ctx, c, newTurn(t, "rewrite this sentence"))
	cancel()
	close(release)
	select {
	case s := <-got:
		full := time.Duration(timeout) * time.Millisecond
		if s.err != nil || !s.ok || s.deadline <= full/2 || s.deadline > full {
			t.Fatalf("shadow context err %v, deadline %v (set %v)", s.err, s.deadline, s.ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shadow voter was not called")
	}
}

func TestShadowSkipsPreviewAndPlainEngines(t *testing.T) {
	rec := newShadowRecorder()
	runner := newShadowRunner([]PluginVoter{rec.voter("shadow", config.WorkScores{Matches: map[string]float64{"translate": .99}})}, nil, 8, 1)
	work := workFixture()
	rule := nativeConfig()
	rule.Rules = []config.Rule{{Name: "Rewrite", Enabled: true, Harness: "codex", Keywords: []string{"rewrite"}, Target: rule.Tiers["default"][0]}}
	// A preview on a shadowed engine queues nothing.
	e := New(nil)
	e.UseShadow(runner)
	if d := e.route(context.Background(), work, newTurn(t, "Translate this sentence"), true); d.Destination != Pending {
		t.Fatal(d)
	}
	if d := e.route(context.Background(), rule, newTurn(t, "rewrite this sentence"), true); d.Destination != Pending {
		t.Fatal(d)
	}
	// An engine without UseShadow, such as eval-router's, queues nothing.
	New(matchTranslate(.99)).Route(context.Background(), work, newTurn(t, "Translate this sentence"))
	runner.Close()
	if got := rec.seen(); len(got) != 0 {
		t.Fatalf("shadow voter saw %q", got)
	}
}
