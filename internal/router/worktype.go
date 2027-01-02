package router

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/ir"
)

type workScorer interface {
	ScoreWorkTypes(context.Context, config.Model, []config.WorkType, string, bool) (config.WorkScores, error)
}

var toolAction = regexp.MustCompile(`(?i)\b(?:run|execute) (?:the |a )?(?:shell|command|script|tests?)\b|\b(?:browse|search) the (?:web|internet)\b|\b(?:use|open) (?:photoshop|illustrator|figma|a browser)\b|\b(?:edit|update|write|modify|patch) (?:the |my |a )?(?:source )?(?:file|repository|repo|codebase)\b`)

// admitExtension merges an admission's extension into d.
func admitExtension(d *Decision, a Admitter, ext json.RawMessage) error {
	if len(ext) == 0 || string(ext) == "null" {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(ext, &fields); err != nil {
		return err
	}
	return d.mergeExtension(a.Namespace(), fields)
}

func (e *Engine) dynamicWork(ctx context.Context, c *config.Config, r *ir.Request, types []config.WorkType, d Decision, start time.Time, preview bool) (final Decision) {
	if r.External || r.Vision || r.NeedsTools || len(r.Tools) > 0 || strings.TrimSpace(r.Prompt) == "" || toolAction.MatchString(r.Prompt) {
		return d
	}
	var eligible []config.WorkType
	var admitBy []Admitter // the admitter of each eligible work type; nil for text
	unknown := false
	for _, w := range types {
		if !w.Enabled {
			continue
		}
		var admitter Admitter
		if w.Capability != config.TextGeneration {
			// A capability with no admitter is ineligible, as if absent.
			if admitter = e.Admitters[w.Capability]; admitter == nil {
				continue
			}
		}
		// Drop candidates that are not local or have another capability
		// before any admitter or availability check: an unavailable model
		// has another capability, so it never reaches either.
		all := w.Candidates
		w.Candidates = nil
		for _, v := range all {
			m, ok := c.Models[v.Model]
			if !ok || !m.Local || m.Capability() != w.Capability {
				continue
			}
			if w.Capability == config.TextGeneration && !compatible(m, r, true) {
				continue
			}
			w.Candidates = append(w.Candidates, v)
		}
		if admitter != nil {
			// Admit each candidate alone, so the vote, not admission order,
			// decides between them. A work type with no candidates left is
			// still admitted once, so a turn it would decline stays declined.
			batches := [][]config.WorkCandidate{nil}
			if len(w.Candidates) > 0 {
				batches = batches[:0]
				for _, v := range w.Candidates {
					batches = append(batches, []config.WorkCandidate{v})
				}
			}
			var kept []config.WorkCandidate
			failed, before, wasUnknown := false, d, unknown
			for _, batch := range batches {
				ids := make([]string, 0, len(batch))
				for _, v := range batch {
					ids = append(ids, v.Model)
				}
				a, err := admitter.Admit(ctx, r, d, preview, w, ids)
				if err != nil {
					failed = true
					break
				}
				if a.DeclineTurn {
					return d
				}
				for _, v := range batch {
					if !slices.Contains(a.Candidates, v.Model) {
						continue
					}
					kept = append(kept, v)
					if !preview {
						continue
					}
					if a.Readiness == "unknown" {
						unknown = true
					}
					if admitExtension(&d, admitter, a.Extension) != nil {
						failed = true
					}
				}
			}
			if failed {
				// A failed admission makes the work type ineligible.
				d, unknown = before, wasUnknown
				continue
			}
			w.Candidates = kept
		}
		if e.available != nil {
			w.Candidates = slices.DeleteFunc(w.Candidates, func(v config.WorkCandidate) bool { return !e.available(v.Model) })
		}
		if len(w.Candidates) > 0 {
			eligible = append(eligible, w)
			admitBy = append(admitBy, admitter)
		}
	}
	if len(eligible) == 0 {
		return d
	}
	d.Stage, d.SchemaValid = "B", false
	for _, w := range eligible {
		for _, v := range w.Candidates {
			if !slices.Contains(d.EligibleModels, v.Model) {
				d.EligibleModels = append(d.EligibleModels, v.Model)
			}
		}
	}
	if preview {
		d.Destination, d.Reason = Pending, "Work type decision required"
		if unknown {
			d.Reason = "Eligible image candidate; worker readiness and decision pending"
		}
		return d
	}
	d.Reason, d.Fallback = "Work type decision unavailable", true
	localOnly := LocalOnly(d.Private, eligible, func(text string) bool {
		return e.scanText(ctx, text, r.Cwd, r.Harness)
	})
	defer func() { e.shadowScore(c, r, eligible, localOnly, final) }()
	voters := e.voters(c, scoreWorkTypes, localOnly)
	if len(voters) == 0 {
		return d
	}
	deadline := start.Add(time.Duration(c.DecisionTimeout) * time.Millisecond)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	undecided := d
	for i, v := range voters {
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			break
		}
		d.DecisionBackend = v.id
		if !v.local {
			e.RemoteDecisions.Add(1)
		}
		call, cancel := context.WithTimeout(ctx, left/time.Duration(len(voters)-i))
		scores, err := v.score(call, eligible, r.Prompt, localOnly)
		expired := call.Err() != nil
		cancel()
		if err != nil || expired {
			continue
		}
		best := -1
		maxP := -1.0
		runner := WorkScore{Score: -1}
		valid := true
		for j, w := range eligible {
			p, ok := scores.Matches[w.ID]
			if !ok || !validConfidence(p) {
				valid = false
				break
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
		if !valid || best < 0 {
			continue
		}
		// A score above .5 matches a work type, a positive local verdict;
		// otherwise the verdict is that none matched, with confidence 1-maxP.
		matched, confidence := maxP > .5, maxP
		if !matched {
			confidence = 1 - maxP
		}
		check := acceptVerdict(c, scoreWorkTypes, r.Prompt, matched, confidence)
		if check == verdictInvalid {
			continue
		}
		d.SchemaValid = true
		d.LeadingScores = []WorkScore{{eligible[best].ID, maxP}}
		if runner.Score >= 0 {
			d.LeadingScores = append(d.LeadingScores, runner)
		}
		d.Confidence = confidence
		if !matched {
			if check == verdictLow {
				continue
			}
			d.Reason, d.Fallback = "No work type matched", false
			return d
		}
		if check == verdictLow {
			d.Reason = "Work type confidence below threshold"
			continue
		}
		if runner.Score >= 0 && maxP-runner.Score+1e-12 < c.WorkTypeMargin {
			d.Reason = "Competing work type scores are within the configured margin"
			continue
		}
		w := eligible[best]
		preferred := -1
		var bestPref float64
		for j, v := range w.Candidates {
			if v.Preference == "" {
				continue
			}
			p := scores.Preferences[w.ID][v.Model]
			if p > .5 && p >= c.Confidence && p <= 1 && p > bestPref {
				preferred, bestPref = j, p
			}
		}
		d.WorkType, d.Tier, d.Capability, d.Destination, d.Fallback = w.ID, w.ID, w.Capability, Local, false
		d.Chain = nil
		d.EligibleModels = nil
		for _, v := range w.Candidates {
			d.EligibleModels = append(d.EligibleModels, v.Model)
		}
		d.Reason = "Work type matched; ordered candidate selected"
		if preferred >= 0 {
			d.Chain = append(d.Chain, w.Candidates[preferred].Model)
			d.Reason = "Work type matched; candidate preference matched"
		}
		for j, v := range w.Candidates {
			if j != preferred {
				d.Chain = append(d.Chain, v.Model)
			}
		}
		d.SelectedCandidate = d.Chain[0]
		if admitter := admitBy[best]; admitter != nil {
			// Admit the ordered chain once more: the admitter may narrow it
			// to what the selected candidate implies, such as an image size.
			a, err := admitter.Admit(ctx, r, undecided, false, w, d.Chain)
			if err != nil || a.DeclineTurn || len(a.Candidates) == 0 || a.Candidates[0] != d.SelectedCandidate {
				return undecided
			}
			keep := func(id string) bool { return !slices.Contains(a.Candidates, id) }
			d.Chain = slices.DeleteFunc(d.Chain, keep)
			d.EligibleModels = slices.DeleteFunc(d.EligibleModels, keep)
			if admitExtension(&d, admitter, a.Extension) != nil {
				return undecided
			}
		}
		return d
	}
	return d
}

func eligibleVoters(c *config.Config, localOnly bool) []string {
	var voters []string
	for _, id := range c.Decision {
		if m := c.Models[id]; m.DecisionOnly() && (!localOnly || m.Local) {
			voters = append(voters, id)
		}
	}
	return voters
}
