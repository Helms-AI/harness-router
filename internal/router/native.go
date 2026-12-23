package router

import (
	"context"
	"strings"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/ir"
)

// The host owns a provider handoff. No provider credential or inference
// endpoint is needed in the gateway for this destination.
const (
	Provider = "provider"
	Local    = "local"
	Block    = "block"
	Pending  = "pending"
)

type ruleConfirmer interface {
	ConfirmLocalRule(context.Context, config.Model, config.Rule, string, bool) (bool, float64, error)
}

func (e *Engine) nativeDecision(ctx context.Context, c *config.Config, r *ir.Request, preview bool) (d Decision) {
	start := time.Now()
	defer func() { d.DecisionMS = float64(time.Since(start).Nanoseconds()) / 1e6 }()
	private := e.sensitive(ctx, c, r) || r.LocalHistory || r.Model == "private" || e.prior(r).Private
	for _, word := range strings.Fields(r.Prompt) {
		if word == "@private" || word == "@local" {
			private = true
			break
		}
	}
	d = Decision{Destination: Provider, Stage: "A", Tier: Provider, Chain: []string{}, Reason: "Continue with the calling harness provider", SchemaValid: true}
	if private {
		d.Destination, d.Private, d.Tier, d.Reason = Block, true, "private", "Private request needs an approved local rule"
	}
	if !r.NewHuman || r.Continuation {
		return d
	}
	rule := workRule(c, r)
	if rule == nil {
		if len(c.WorkTypes) == 0 {
			return d
		}
		return e.dynamicWork(ctx, c, r, c.WorkTypes, d, start, preview)
	}
	if w := c.WorkType(rule.Target); w != nil {
		d.MatchedRule = rule.Name
		return e.dynamicWork(ctx, c, r, []config.WorkType{*w}, d, start, preview)
	}
	d.MatchedRule = rule.Name
	if rule.Target == "private" {
		d.Destination, d.Private, d.Tier, d.Reason = Block, true, "private", "Private rule requires local approval"
	}
	if d.Private && r.External {
		d.Reason = "Private external media blocked"
		return d
	}
	ids := c.Tiers[rule.Target]
	if _, exists := c.Models[rule.Target]; exists {
		ids = []string{rule.Target}
	}
	for _, id := range ids {
		if !c.Models[id].Local {
			return d
		}
	}
	local := candidates(c, r, rule.Target, "", true)
	if len(local) == 0 {
		if d.Private {
			d.Reason = "No compatible local backend for the private rule"
		}
		return d
	}
	d.EligibleModels = local
	d.Stage, d.SchemaValid = "B", false
	if preview {
		d.Destination, d.Reason, d.Tier = Pending, "Decision model approval required", rule.Target
		return d
	}
	d.Fallback = true
	if !d.Private {
		d.Reason = "Local routing was not confirmed"
	}
	defer func() { e.shadowConfirm(c, r, *rule, d) }()
	voters := e.voters(c, confirmRule, d.Private)
	if len(voters) == 0 {
		return d
	}
	deadline := start.Add(time.Duration(c.DecisionTimeout) * time.Millisecond)
	if outer, exists := ctx.Deadline(); exists && outer.Before(deadline) {
		deadline = outer
	}
	for index, v := range voters {
		remaining := time.Until(deadline)
		if remaining <= 0 || ctx.Err() != nil {
			break
		}
		d.DecisionBackend = v.id
		if !v.local {
			e.RemoteDecisions.Add(1)
		}
		attempt, cancel := context.WithTimeout(ctx, remaining/time.Duration(len(voters)-index))
		allow, confidence, err := v.confirm(attempt, *rule, r.Prompt, d.Private)
		expired := attempt.Err() != nil
		cancel()
		if err != nil || expired {
			continue
		}
		check := acceptVerdict(c, confirmRule, r.Prompt, allow, confidence)
		if check == verdictInvalid {
			continue
		}
		d.Confidence, d.SchemaValid = confidence, true
		if check == verdictLow {
			continue
		}
		d.Fallback = false
		if allow {
			d.Destination, d.Tier, d.Chain, d.Reason = Local, rule.Target, local, "Decision model approved local rule"
			d.SelectedCandidate, d.Capability = local[0], config.TextGeneration
		} else if d.Private {
			d.Reason = "Decision model declined private local execution"
		} else {
			d.Reason = "Decision model deferred to the calling harness provider"
		}
		return d
	}
	return d
}
