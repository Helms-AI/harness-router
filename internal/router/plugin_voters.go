package router

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/egress"
	"github.com/ryanhelms/harness-router/internal/ir"
)

// PluginVoter is a decision voter contributed by a plugin. A nil question
// function means the plugin does not answer that question. Plugin voters
// are asked after the configured decision models, and the router applies
// the same verdict checks to them (acceptVerdict).
type PluginVoter struct {
	// ID names the voter in Decision.DecisionBackend: the plugin's ID.
	ID string
	// Internal marks a built-in, in-process plugin.
	Internal bool
	// Local claims local execution. Only an internal plugin's claim counts:
	// any other plugin voter never sees a private or local-only turn.
	Local bool
	// ConfirmRule answers the same question as a decision model's
	// ConfirmLocalRule: may this matched rule run locally, and how sure is it.
	ConfirmRule func(ctx context.Context, rule config.Rule, prompt string, private bool) (bool, float64, error)
	// ScoreWorkTypes answers the same question as a decision model's
	// ScoreWorkTypes.
	ScoreWorkTypes func(ctx context.Context, types []config.WorkType, prompt string, localOnly bool) (config.WorkScores, error)
}

var pluginVoters struct {
	sync.RWMutex
	list []PluginVoter
}

// SetPluginVoters replaces the plugin voters and returns a function that
// restores the previous ones. The composition root sets them; tests restore
// them. None are set by default.
func SetPluginVoters(voters []PluginVoter) (restore func()) {
	pluginVoters.Lock()
	defer pluginVoters.Unlock()
	prev := pluginVoters.list
	pluginVoters.list = append([]PluginVoter(nil), voters...)
	return func() {
		pluginVoters.Lock()
		defer pluginVoters.Unlock()
		pluginVoters.list = prev
	}
}

// PluginVoters returns a copy of the set plugin voters.
func PluginVoters() []PluginVoter {
	return append([]PluginVoter(nil), currentPluginVoters()...)
}

// currentPluginVoters returns the set list without copying it: Set replaces
// the list and never changes it in place.
func currentPluginVoters() []PluginVoter {
	pluginVoters.RLock()
	defer pluginVoters.RUnlock()
	return pluginVoters.list
}

// voter is one entry of the router's voter list: a configured decision model
// or a plugin voter. A nil question function means it does not answer it.
type voter struct {
	id      string
	local   bool
	confirm func(context.Context, config.Rule, string, bool) (bool, float64, error)
	score   func(context.Context, []config.WorkType, string, bool) (config.WorkScores, error)
}

type question int

const (
	confirmRule question = iota
	scoreWorkTypes
)

// voters returns, in order, the voters that answer q: the configured
// decision models, then the plugin voters. A local-only turn keeps only
// local voters; a plugin voter is local only if it is internal.
func (e *Engine) voters(c *config.Config, q question, localOnly bool) []voter {
	var out []voter
	switch q {
	case confirmRule:
		if client, ok := e.Client.(ruleConfirmer); ok {
			for _, id := range eligibleVoters(c, localOnly) {
				m := c.Models[id]
				out = append(out, voter{id: id, local: m.Local, confirm: func(ctx context.Context, rule config.Rule, prompt string, private bool) (bool, float64, error) {
					return client.ConfirmLocalRule(ctx, m, rule, prompt, private)
				}})
			}
		}
	case scoreWorkTypes:
		if scorer, ok := e.Client.(workScorer); ok {
			for _, id := range eligibleVoters(c, localOnly) {
				m := c.Models[id]
				out = append(out, voter{id: id, local: m.Local, score: func(ctx context.Context, types []config.WorkType, prompt string, localOnly bool) (config.WorkScores, error) {
					return scorer.ScoreWorkTypes(ctx, m, types, prompt, localOnly)
				}})
			}
		}
	}
	for _, p := range currentPluginVoters() {
		local := p.Internal && p.Local
		if localOnly && !local {
			continue
		}
		v := voter{id: p.ID, local: local, confirm: p.ConfirmRule, score: p.ScoreWorkTypes}
		if (q == confirmRule && v.confirm == nil) || (q == scoreWorkTypes && v.score == nil) {
			continue
		}
		out = append(out, v)
	}
	return out
}

type verdictCheck int

const (
	// verdictInvalid: skip the voter as if it had failed.
	verdictInvalid verdictCheck = iota
	// verdictLow: a valid verdict under the confidence floor.
	verdictLow
	// verdictAccepted: a valid verdict at or above the floor.
	verdictAccepted
)

// acceptVerdict is the kernel's check of one voter's verdict, for every
// voter, model or plugin. A confidence that is NaN or outside 0–1 is
// invalid, and so is a positive local verdict for a prompt that tries to
// dictate routing. A valid confidence under c.Confidence is low.
func acceptVerdict(c *config.Config, q question, prompt string, local bool, confidence float64) verdictCheck {
	if !validConfidence(confidence) {
		return verdictInvalid
	}
	if local && (egress.RoutingDirective(prompt) || (q == scoreWorkTypes && egress.ScoreDirective(prompt))) {
		return verdictInvalid
	}
	if confidence < c.Confidence {
		return verdictLow
	}
	return verdictAccepted
}

// validConfidence reports whether p is a number in 0–1.
func validConfidence(p float64) bool { return !math.IsNaN(p) && p >= 0 && p <= 1 }

// LocalOnly reports whether a work-type decision must stay with local
// voters: the turn is private, or sensitive reports that the metadata of an
// eligible work type (name, description, examples, candidate preferences)
// holds a credential. User-authored metadata may itself contain one. The
// engine passes its DLP scanner; a nil sensitive falls back to the built-in
// secret pattern, so the check never fails open.
func LocalOnly(private bool, types []config.WorkType, sensitive func(text string) bool) bool {
	if private {
		return true
	}
	if sensitive == nil {
		sensitive = secret.MatchString
	}
	for _, w := range types {
		var metadata strings.Builder
		metadata.WriteString(w.Name + "\n" + w.Description + "\n" + strings.Join(w.PositiveExamples, "\n") + "\n" + strings.Join(w.NegativeExamples, "\n"))
		for _, v := range w.Candidates {
			metadata.WriteString("\n" + v.Preference)
		}
		if sensitive(metadata.String()) {
			return true
		}
	}
	return false
}

// shadowConfirm queues the rule confirmation of a final live decision d
// for the shadow voters. A private turn is never queued.
func (e *Engine) shadowConfirm(c *config.Config, r *ir.Request, rule config.Rule, d Decision) {
	s := e.shadow.Load()
	if s == nil || d.Private || !s.answers(ShadowConfirmRule) {
		return
	}
	rule.Keywords = slices.Clone(rule.Keywords)
	s.enqueue(shadowJob{question: ShadowConfirmRule, rule: rule, prompt: r.Prompt, harness: r.Harness, cwd: r.Cwd, floor: c.Confidence, margin: c.WorkTypeMargin, timeout: time.Duration(c.DecisionTimeout) * time.Millisecond, live: liveVerdict(d)})
}

// shadowScore queues the work-type scoring of a final live decision d for
// the shadow voters. A private or local-only turn is never queued:
// localOnly is the live loop's LocalOnly result, from the engine's DLP
// scanner.
func (e *Engine) shadowScore(c *config.Config, r *ir.Request, types []config.WorkType, localOnly bool, d Decision) {
	s := e.shadow.Load()
	if s == nil || d.Private || localOnly || !s.answers(ShadowScoreWorkTypes) {
		return
	}
	copied := make([]config.WorkType, len(types))
	for i, w := range types {
		w.PositiveExamples = slices.Clone(w.PositiveExamples)
		w.NegativeExamples = slices.Clone(w.NegativeExamples)
		w.Candidates = slices.Clone(w.Candidates)
		copied[i] = w
	}
	s.enqueue(shadowJob{question: ShadowScoreWorkTypes, types: copied, prompt: r.Prompt, harness: r.Harness, cwd: r.Cwd, floor: c.Confidence, margin: c.WorkTypeMargin, timeout: time.Duration(c.DecisionTimeout) * time.Millisecond, live: liveVerdict(d)})
}
