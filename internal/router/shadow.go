package router

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
)

// Shadow mode asks non-internal voters the live question after the live
// decision is final, off the request path. A bounded queue holds the jobs
// and drops when full; workers ask each shadow voter and pass both
// verdicts to a sink. The live decision never waits for, reads or changes
// because of a shadow verdict. Private and local-only turns are never
// queued.

// Shadow queue settings. They are code settings, not config.yaml keys.
const (
	shadowQueueSize = 64
	shadowWorkers   = 2
)

// Shadow question kinds, as voter.v1 names them.
const (
	ShadowConfirmRule    = "confirm_rule"
	ShadowScoreWorkTypes = "score_work_types"
)

// Shadow error codes. A plugin's own error text is never passed on.
const (
	ShadowErrTimeout = "timeout"
	ShadowErrFailed  = "error"
	ShadowErrInvalid = "invalid"
)

// ShadowVerdict is one verdict as the router reads it.
type ShadowVerdict struct {
	// Valid is set when a verdict passed the kernel checks.
	Valid bool
	// Local is a local approval of the rule, or a work type that matched
	// and would be acted on.
	Local bool
	// WorkType is the matched work type, for score_work_types.
	WorkType   string
	Confidence float64
}

// ShadowResult is one shadow voter's answer beside the live verdict. It
// holds identifiers and verdicts, never prompt, rule or work-type text.
type ShadowResult struct {
	Time     time.Time
	Plugin   string
	Question string
	// Harness and Cwd identify the turn's workspace.
	Harness, Cwd string
	Live, Shadow ShadowVerdict
	// Agree is set when both verdicts are valid and act the same way.
	Agree   bool
	Latency time.Duration
	// Error is "" or one of the ShadowErr codes.
	Error string
}

// ShadowSink receives shadow results on a shadow worker.
type ShadowSink func(ShadowResult)

// shadowJob is one queued turn. It holds the prompt in memory only.
type shadowJob struct {
	question     string
	rule         config.Rule
	types        []config.WorkType
	prompt       string
	harness, cwd string
	floor        float64
	margin       float64
	timeout      time.Duration
	live         ShadowVerdict
}

// ShadowRunner runs shadow voters. Close it at shutdown.
type ShadowRunner struct {
	voters []PluginVoter
	sink   ShadowSink
	jobs   chan shadowJob
	drops  atomic.Uint64
	base   context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

// NewShadowRunner starts the shadow workers for voters. sink may be nil.
func NewShadowRunner(voters []PluginVoter, sink ShadowSink) *ShadowRunner {
	return newShadowRunner(voters, sink, shadowQueueSize, shadowWorkers)
}

func newShadowRunner(voters []PluginVoter, sink ShadowSink, size, workers int) *ShadowRunner {
	s := &ShadowRunner{voters: slices.Clone(voters), sink: sink, jobs: make(chan shadowJob, size)}
	s.base, s.cancel = context.WithCancel(context.Background())
	for range workers {
		s.wg.Add(1)
		go s.work()
	}
	return s
}

// Drops returns how many jobs were dropped because the queue was full or
// the runner was closed.
func (s *ShadowRunner) Drops() uint64 { return s.drops.Load() }

// Close stops taking jobs, cancels the calls in progress and waits for the
// workers. Queued jobs are dropped. It is safe to call more than once.
func (s *ShadowRunner) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.jobs)
	}
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

// answers reports whether any shadow voter answers question.
func (s *ShadowRunner) answers(question string) bool {
	for _, v := range s.voters {
		if (question == ShadowConfirmRule && v.ConfirmRule != nil) || (question == ShadowScoreWorkTypes && v.ScoreWorkTypes != nil) {
			return true
		}
	}
	return false
}

// enqueue queues j without blocking. A full queue or a closed runner
// drops it and counts the drop.
func (s *ShadowRunner) enqueue(j shadowJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.drops.Add(1)
		return
	}
	select {
	case s.jobs <- j:
	default:
		s.drops.Add(1)
	}
}

func (s *ShadowRunner) work() {
	defer s.wg.Done()
	for j := range s.jobs {
		for _, v := range s.voters {
			if s.base.Err() != nil {
				break
			}
			s.ask(v, j)
		}
	}
}

// ask asks v the job's question with its own deadline, detached from the
// request, and passes the result to the sink.
func (s *ShadowRunner) ask(v PluginVoter, j shadowJob) {
	if (j.question == ShadowConfirmRule && v.ConfirmRule == nil) || (j.question == ShadowScoreWorkTypes && v.ScoreWorkTypes == nil) {
		return
	}
	ctx, cancel := context.WithTimeout(s.base, j.timeout)
	defer cancel()
	start := time.Now()
	var verdict ShadowVerdict
	var err error
	c := &config.Config{Confidence: j.floor, WorkTypeMargin: j.margin}
	if j.question == ShadowConfirmRule {
		var allow bool
		var confidence float64
		if allow, confidence, err = v.ConfirmRule(ctx, j.rule, j.prompt, false); err == nil {
			verdict, err = confirmShadowVerdict(c, j.prompt, allow, confidence)
		}
	} else {
		var scores config.WorkScores
		if scores, err = v.ScoreWorkTypes(ctx, slices.Clone(j.types), j.prompt, false); err == nil {
			verdict, err = scoreShadowVerdict(c, j.types, j.prompt, scores)
		}
	}
	expired := ctx.Err()
	if s.base.Err() != nil {
		return // closed: nothing is recorded during shutdown
	}
	r := ShadowResult{Time: start, Plugin: v.ID, Question: j.question, Harness: j.harness, Cwd: j.cwd, Live: j.live, Latency: time.Since(start)}
	switch {
	case expired != nil:
		r.Error = ShadowErrTimeout
	case errors.Is(err, errShadowInvalid):
		r.Error = ShadowErrInvalid
	case err != nil:
		r.Error = ShadowErrFailed
	default:
		r.Shadow = verdict
		r.Agree = r.Live.Valid && verdict.Valid && r.Live.Local == verdict.Local && r.Live.WorkType == verdict.WorkType
	}
	if s.sink != nil {
		s.sink(r)
	}
}

var errShadowInvalid = errors.New("router: shadow verdict failed the kernel checks")

// confirmShadowVerdict reads a confirm_rule answer as the live loop does.
func confirmShadowVerdict(c *config.Config, prompt string, allow bool, confidence float64) (ShadowVerdict, error) {
	check := acceptVerdict(c, confirmRule, prompt, allow, confidence)
	if check == verdictInvalid {
		return ShadowVerdict{}, errShadowInvalid
	}
	return ShadowVerdict{Valid: true, Local: allow && check == verdictAccepted, Confidence: confidence}, nil
}

// scoreShadowVerdict reads a score_work_types answer as the live loop
// does: every type needs a valid score, a score above .5 matches, and a
// match acts only at or above the floor and outside the margin.
func scoreShadowVerdict(c *config.Config, types []config.WorkType, prompt string, scores config.WorkScores) (ShadowVerdict, error) {
	best, maxP, runner := -1, -1.0, -1.0
	for i, w := range types {
		p, ok := scores.Matches[w.ID]
		if !ok || !validConfidence(p) {
			return ShadowVerdict{}, errShadowInvalid
		}
		if p > maxP {
			if best >= 0 {
				runner = maxP
			}
			best, maxP = i, p
		} else if p > runner {
			runner = p
		}
	}
	if best < 0 {
		return ShadowVerdict{}, errShadowInvalid
	}
	matched, confidence := maxP > .5, maxP
	if !matched {
		confidence = 1 - maxP
	}
	check := acceptVerdict(c, scoreWorkTypes, prompt, matched, confidence)
	if check == verdictInvalid {
		return ShadowVerdict{}, errShadowInvalid
	}
	v := ShadowVerdict{Valid: true, Confidence: confidence}
	if matched && check == verdictAccepted && (runner < 0 || maxP-runner+1e-12 >= c.WorkTypeMargin) {
		v.Local, v.WorkType = true, types[best].ID
	}
	return v, nil
}

// UseShadow makes e queue shadow jobs on s after each live decision. Only
// the daemon's engine uses it: evaluation and preview engines never queue.
func (e *Engine) UseShadow(s *ShadowRunner) { e.shadow.Store(s) }

// liveVerdict reads the live decision d as a verdict.
func liveVerdict(d Decision) ShadowVerdict {
	return ShadowVerdict{Valid: d.SchemaValid, Local: d.Destination == Local, WorkType: d.WorkType, Confidence: d.Confidence}
}
