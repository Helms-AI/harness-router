package router

import (
	"context"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
)

type workScorer interface {
	ScoreWorkTypes(context.Context, config.Model, []config.WorkType, string, bool) (config.WorkScores, error)
}

var (
	dimensions             = regexp.MustCompile(`(?i)\b([0-9]{1,6})\s*(?:px\s*)?(?:x|×|by)\s*([0-9]{1,6})(?:\s*px)?\b`)
	aspect                 = regexp.MustCompile(`\b([0-9]{1,3})\s*:\s*([0-9]{1,3})\b`)
	incidentalSize         = regexp.MustCompile(`(?i)\b(?:legible|readable|recognizable|visible|clear|recognisable|viewed|displayed|shown|scales? down|when scaled|shrunk)\s+(?:(?:down|even|when|only)\s+){0,3}(?:at|to|as small as|as)\s+(?:just\s+)?[0-9]{1,6}\s*(?:px|pixels?)\b`)
	pixels                 = regexp.MustCompile(`(?i)\b([0-9]{2,6})\s*(?:px|pixels?)\b`)
	squareSide             = regexp.MustCompile(`(?i)\b([0-9]{2,6})\s*(?:[- ]pixel\s+)?square\b`)
	explicitOrientation    = regexp.MustCompile(`(?i)\b(panoram(?:ic|a)|widescreen|non[- ]square|cinemascope|ultrawide|a[0-6][ -](poster|print|paper))\b|\b(portrait|landscape|horizontal|vertical|wide|tall)[ -]+(orientation|aspect|format|layout|image|canvas|poster|banner)\b`)
	edits                  = regexp.MustCompile(`(?i)\b(inpaint|outpaint|upscal(?:e|ing)|retouch|crop|resize|remove (?:the )?background)\b|\b(edit|modify|change|erase|replace|remove|transform|redraw|recolor)\b.{0,65}\b(this|the|my|original|attached|existing|previous|uploaded|provided)\s+(image|photo|poster|picture|logo|illustration|background)\b|\b(edit|modify|change|enhance)\s+(?:this|that|it)\b`)
	toolAction             = regexp.MustCompile(`(?i)\b(?:run|execute) (?:the |a )?(?:shell|command|script|tests?)\b|\b(?:browse|search) the (?:web|internet)\b|\b(?:use|open) (?:photoshop|illustrator|figma|a browser)\b|\b(?:edit|update|write|modify|patch) (?:the |my |a )?(?:source )?(?:file|repository|repo|codebase)\b`)
	asksImage              = regexp.MustCompile(`(?i)\b(?:draw|render|paint|illustrate|sketch)\b|\b(?:make|generate|create|design|produce|need|want)\b.{0,96}\b(?:image|picture|poster|graphic|illustration|banner|photo|photograph|logo|wallpaper|portrait|artwork|painting|watercolou?r|album cover|book cover|sticker|icon|thumbnail)\b`)
	imageMeta              = regexp.MustCompile(`(?i)^\s*(?:(?:@local|@private|please|can you|could you)\s+)*(?:(?:explain|describe|discuss|debug|review|compare|analy[sz]e|critique|teach|implement|refactor|test)\b|(?:how|why|what) (?:do|can|does|to|is|are|would|should)\b)|\b(?:write|create|generate|draft|give|suggest|improve|rewrite|brainstorm|provide|compose)\s+(?:(?:me|us|an?|the|some|short|brief|detailed|sample|example|set of|step[- ]by[- ]step|python|javascript|typescript|go|rust|java|swift|image[- ]generation|text[- ]to[- ]image|midjourney|system|better)\s+){0,8}(?:code|function|program|method|script|module|caption|prompts?|outline|instructions|tutorial|manual|guidelines|copy|description)\b|\b(?:do (?:not|n.t)|don.t|never) (?:draw|render|generate an image|create an image)\b`)
	explicitSide           = regexp.MustCompile(`(?i)\b(?:width|height|side length|size)\s*(?:of\s+|[:=]\s*)?([0-9]{2,6})\b|\bsquare\s+(?:at\s+|of\s+)?([0-9]{2,6})\b`)
	unsupportedImageOutput = regexp.MustCompile(`(?i)\b(?:transparent background|alpha channel|vector (?:file|output|format)|(?:as|in|create|generate|provide|deliver|export(?:ed)? (?:to|as)|format[:=]?)\s+(?:an?\s+)?(?:svg|jp[e]?g|webp|gif|pdf|tiff)|[0-9]+[kp] resolution|[0-9]{3,4}p|[3-9]k)\b|\b(?:draw|render|make|generate|create|design|produce)\s+(?:me\s+)?(?:[2-9][0-9]*|two|three|four|five|several|multiple)\s+(?:(?:different|separate|distinct|individual)\s+)?(?:pictures|images|posters|outputs|files|illustrations|variations)\b`)
)

// Determine the square generator preset while preserving explicit constraints.
// Never silently downscale a requested size or crop to a different aspect.
func imageRequestSize(prompt string) (int, bool) {
	if explicitOrientation.MatchString(prompt) || edits.MatchString(prompt) || unsupportedImageOutput.MatchString(prompt) {
		return 0, false
	}
	prompt = incidentalSize.ReplaceAllString(prompt, "")
	size := 0
	add := func(n int) bool {
		if n < 1 || n > 16384 || size != 0 && size != n {
			return false
		}
		size = n
		return true
	}
	for _, m := range dimensions.FindAllStringSubmatch(prompt, -1) {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		if a != b || !add(a) {
			return 0, false
		}
	}
	for _, m := range aspect.FindAllStringSubmatch(prompt, -1) {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		if a != b || a == 0 {
			return 0, false
		}
	}
	for _, re := range []*regexp.Regexp{pixels, squareSide} {
		for _, m := range re.FindAllStringSubmatch(prompt, -1) {
			n, _ := strconv.Atoi(m[1])
			if !add(n) {
				return 0, false
			}
		}
	}
	for _, m := range explicitSide.FindAllStringSubmatch(prompt, -1) {
		for _, group := range m[1:] {
			if group != "" {
				v, _ := strconv.Atoi(group)
				if !add(v) {
					return 0, false
				}
			}
		}
	}

	return size, true
}

func (e *Engine) dynamicWork(ctx context.Context, c *config.Config, r *ir.Request, types []config.WorkType, d Decision, start time.Time, preview bool) Decision {
	if r.External || r.Vision || r.NeedsTools || len(r.Tools) > 0 || strings.TrimSpace(r.Prompt) == "" || toolAction.MatchString(r.Prompt) {
		return d
	}
	var eligible []config.WorkType
	size := 0
	checkedImage := false
	for _, w := range types {
		if !w.Enabled {
			continue
		}
		if w.Capability == config.ImageGeneration {
			// Avoid sending unrelated coding or explanatory turns to a remote
			// voter just because an image work type is enabled.
			if imageMeta.MatchString(r.Prompt) || d.MatchedRule == "" && !asksImage.MatchString(r.Prompt) && !slices.ContainsFunc(w.PositiveExamples, func(example string) bool { return strings.EqualFold(example, strings.TrimSpace(r.Prompt)) }) {
				continue
			}
			if len(r.Prompt) > 12288 || strings.IndexByte(r.Prompt, 0) >= 0 {
				return d
			}
			if !checkedImage {
				checkedImage = true
				var ok bool
				size, ok = imageRequestSize(r.Prompt)
				if !ok {
					return d
				}
			}
		}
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
			if w.Capability == config.ImageGeneration {
				worker, registered := config.ImageWorker(v.Model)
				if !registered || size > 0 && !worker.SupportsSize(size) || !preview && e.Available == nil {
					continue
				}
				if preview && e.Available == nil {
					d.WorkerReadiness = "unknown"
				}
			}
			if e.Available != nil && !e.Available(v.Model, m) {
				continue
			}
			w.Candidates = append(w.Candidates, v)
		}
		if len(w.Candidates) > 0 {
			eligible = append(eligible, w)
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
		if d.WorkerReadiness == "unknown" {
			d.Reason = "Eligible image candidate; worker readiness and decision pending"
		}
		return d
	}
	d.Reason, d.Fallback = "Work type decision unavailable", true
	scorer, ok := e.Client.(workScorer)
	if !ok {
		return d
	}
	// User-authored examples or preferences may themselves contain credentials.
	localOnly := d.Private
	for _, w := range eligible {
		if localOnly {
			break
		}
		var metadata strings.Builder
		metadata.WriteString(w.Name + "\n" + w.Description + "\n" + strings.Join(w.PositiveExamples, "\n") + "\n" + strings.Join(w.NegativeExamples, "\n"))
		for _, v := range w.Candidates {
			metadata.WriteString("\n" + v.Preference)
		}
		localOnly = secret.MatchString(metadata.String())
	}
	voters := eligibleVoters(c, localOnly)
	deadline := start.Add(time.Duration(c.DecisionTimeout) * time.Millisecond)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	for i, id := range voters {
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			break
		}
		m := c.Models[id]
		d.DecisionBackend = id
		if !m.Local {
			e.RemoteDecisions.Add(1)
		}
		call, cancel := context.WithTimeout(ctx, left/time.Duration(len(voters)-i))
		scores, err := scorer.ScoreWorkTypes(call, m, eligible, r.Prompt, localOnly)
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
			if !ok || math.IsNaN(p) || p < 0 || p > 1 {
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
		d.SchemaValid = true
		d.LeadingScores = []WorkScore{{eligible[best].ID, maxP}}
		if runner.Score >= 0 {
			d.LeadingScores = append(d.LeadingScores, runner)
		}
		if maxP <= .5 {
			d.Confidence = 1 - maxP
			if d.Confidence < c.Confidence {
				continue
			}
			d.Reason, d.Fallback = "No work type matched", false
			return d
		}
		d.Confidence = maxP
		if maxP < c.Confidence {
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
		if w.Capability == config.ImageGeneration {
			if size == 0 {
				w, _ := config.ImageWorker(d.SelectedCandidate)
				size = w.SquareSizes[0]
				if w.SupportsSize(1024) {
					size = 1024
				}
				supports := func(id string) bool { w, _ := config.ImageWorker(id); return !w.SupportsSize(size) }
				d.Chain = slices.DeleteFunc(d.Chain, supports)
				d.EligibleModels = slices.DeleteFunc(d.EligibleModels, supports)
			}
			d.ImageSize = size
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
