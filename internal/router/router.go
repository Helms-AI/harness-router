package router

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/ir"
	"github.com/ryanhelms/harness-router/internal/spi"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Classifier interface {
	Classify(context.Context, config.Model, string, string) (string, error)
}
type WorkScore struct {
	WorkType string  `json:"work_type"`
	Score    float64 `json:"score"`
}
type Decision struct {
	LeadingScores     []WorkScore `json:"leading_scores,omitempty"`
	WorkType          string      `json:"work_type,omitempty"`
	Capability        string      `json:"capability,omitempty"`
	SelectedCandidate string      `json:"selected_candidate,omitempty"`
	EligibleModels    []string    `json:"eligible_models,omitempty"`
	Destination       string      `json:"destination,omitempty"`
	Stage             string      `json:"stage"`
	Tier              string      `json:"tier"`
	Confidence        float64     `json:"confidence"`
	Reason            string      `json:"reason"`
	MatchedRule       string      `json:"matched_rule,omitempty"`
	DecisionBackend   string      `json:"decision_backend"`
	DecisionMS        float64     `json:"decision_ms"`
	Fallback          bool        `json:"decision_fallback"`
	Private           bool        `json:"private"`
	SchemaValid       bool        `json:"schema_valid"`
	Chain             []string    `json:"chain"`
	// Extensions carries plugin data keyed by namespace. Telemetry sanitizes it
	// when recorded; private decisions record only the kernel's allowlist
	// (ingress privateAllowlist).
	Extensions map[string]json.RawMessage `json:"extensions,omitempty"`
}

// imagesNamespace is the Extensions key of the images plugin. The router
// keeps read access for MarshalJSON's top-level image_size and
// worker_readiness keys and for ingress; the images admitter writes it.
const imagesNamespace = "images"

// imagesExtension is the part of Extensions["images"] the router reads. The
// object may hold other keys (ingress adds job_id); reading ignores them.
type imagesExtension struct {
	Size            int    `json:"size,omitempty"`
	WorkerReadiness string `json:"worker_readiness,omitempty"`
}

func (d Decision) imagesExtension() imagesExtension {
	var x imagesExtension
	if raw, ok := d.Extensions[imagesNamespace]; ok {
		_ = json.Unmarshal(raw, &x)
	}
	return x
}

// ImageSize is the square image size chosen for an image decision, or 0.
func (d Decision) ImageSize() int { return d.imagesExtension().Size }

// WorkerReadiness is "unknown" when a preview could not check image workers,
// otherwise "".
func (d Decision) WorkerReadiness() string { return d.imagesExtension().WorkerReadiness }

// MergeImagesExtension sets keys in Extensions["images"] and keeps every other
// key already in that object. It copies the Extensions map first, because
// decisions are passed by value and copies share it.
func (d *Decision) MergeImagesExtension(fields map[string]any) error {
	raw := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw[k] = b
	}
	return d.mergeExtension(imagesNamespace, raw)
}

// MergeExtension merges the JSON object obj into Extensions[namespace]: its
// keys replace the same keys, and every other key is kept. It fails, and
// changes nothing, when obj or the entry already there is not a JSON
// object.
func (d *Decision) MergeExtension(namespace string, obj json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(obj, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("router: extension is not a JSON object")
	}
	return d.mergeExtension(namespace, fields)
}

// mergeExtension sets keys in Extensions[namespace] and keeps every other key
// already in that object, on a copy of the Extensions map.
func (d *Decision) mergeExtension(namespace string, fields map[string]json.RawMessage) error {
	obj := map[string]json.RawMessage{}
	if raw, ok := d.Extensions[namespace]; ok {
		if err := json.Unmarshal(raw, &obj); err != nil {
			return err
		}
		if obj == nil {
			obj = map[string]json.RawMessage{}
		}
	}
	for k, v := range fields {
		obj[k] = v
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	ext := make(map[string]json.RawMessage, len(d.Extensions)+1)
	for k, v := range d.Extensions {
		ext[k] = v
	}
	ext[namespace] = b
	d.Extensions = ext
	return nil
}

// MarshalJSON keeps the top-level image_size and worker_readiness keys that
// /_router/test-route clients read, now sourced from Extensions["images"].
func (d Decision) MarshalJSON() ([]byte, error) {
	type plain Decision
	x := d.imagesExtension()
	return json.Marshal(struct {
		plain
		ImageSize       int    `json:"image_size,omitempty"`
		WorkerReadiness string `json:"worker_readiness,omitempty"`
	}{plain(d), x.Size, x.WorkerReadiness})
}

type session struct {
	Backend, Tier, Scope string
	Cache                int
	Private              bool
	Expires              time.Time
}

// Admission is what an admitter decides for one enabled work type.
type Admission struct {
	// Candidates the turn may use, in the order given. None: the work type
	// is not eligible for this turn.
	Candidates []string
	// Readiness is "unknown" for a preview that did not check workers.
	Readiness string
	// DeclineTurn stops work-type routing: the router keeps the decision it
	// had, such as for a prompt that is too long.
	DeclineTurn bool
	// Extension is a JSON object merged into Extensions[Namespace()]. The
	// router keeps it on a preview, and on a routed decision only from the
	// admission of the selected chain.
	Extension json.RawMessage
}

// Admitter decides which candidates of a work type with a non-text
// capability a turn may use. The router has already dropped candidates
// that are not local or have another capability, so an unavailable model
// never reaches an admitter. A non-text capability with no admitter is
// ineligible: its work types route as if they were absent.
//
// After the vote the router admits the ordered chain once more, selected
// candidate first, and keeps the candidates and extension of that call.
type Admitter interface {
	// Namespace is the Extensions key the admitter writes: its plugin ID.
	Namespace() string
	Admit(ctx context.Context, r *ir.Request, d Decision, preview bool, w config.WorkType, candidates []string) (Admission, error)
}

// AdmitterFactory returns an admitter whose non-preview admissions use
// ready to check that a model can run now. With a nil ready, nothing runs:
// a non-preview admission keeps no candidates.
type AdmitterFactory func(ready func(model string) bool) Admitter

var admitters = struct {
	sync.RWMutex
	byCapability map[string]AdmitterFactory
}{byCapability: map[string]AdmitterFactory{}}

// SetAdmitter sets the admitter of a non-text capability, or removes it when
// f is nil, and returns a function that restores the previous one. The
// composition root sets it; tests restore it.
func SetAdmitter(capability string, f AdmitterFactory) (restore func()) {
	admitters.Lock()
	defer admitters.Unlock()
	prev, had := admitters.byCapability[capability]
	if f == nil {
		delete(admitters.byCapability, capability)
	} else {
		admitters.byCapability[capability] = f
	}
	return func() {
		admitters.Lock()
		defer admitters.Unlock()
		if had {
			admitters.byCapability[capability] = prev
		} else {
			delete(admitters.byCapability, capability)
		}
	}
}

// Admitters returns the set admitters, bound to ready. New seeds an engine
// with Admitters(nil), which suits previews; an engine that routes turns
// for execution sets Admitters(ready) with its worker queue's check.
func Admitters(ready func(model string) bool) map[string]Admitter {
	admitters.RLock()
	defer admitters.RUnlock()
	out := make(map[string]Admitter, len(admitters.byCapability))
	for capability, f := range admitters.byCapability {
		if a := f(ready); a != nil {
			out[capability] = a
		}
	}
	return out
}

type Engine struct {
	// Admitters holds the admitter of each non-text capability.
	Admitters map[string]Admitter
	// available simulates installed models for the evaluator; nil allows all.
	available       func(string) bool
	Client          Classifier
	spi             *spi.Container
	mu              sync.Mutex
	sessions        map[string]session
	RemoteDecisions atomic.Uint64
	// shadow, if set, runs shadow voters after each live decision.
	shadow atomic.Pointer[ShadowRunner]
}

func New(c Classifier) *Engine {
	return &Engine{Client: c, Admitters: Admitters(nil), spi: spi.NewContainer(spi.WithCaller("harness-router/router")), sessions: make(map[string]session)}
}
func scope(r *ir.Request) string { return r.Harness + "\x00" + r.Cwd }
func (e *Engine) Commit(r *ir.Request, d Decision, backend, id string, cache int) {
	if backend == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sessions) > 8192 {
		now := time.Now()
		for k, s := range e.sessions {
			if now.After(s.Expires) || len(e.sessions) > 8192 {
				delete(e.sessions, k)
			}
		}
	}
	s := session{backend, d.Tier, scope(r), cache, d.Private, time.Now().Add(24 * time.Hour)}
	e.sessions[r.Session] = s
	if id != "" {
		e.sessions["response:"+scope(r)+"\x00"+id] = s
	}
}

// RestoreOrigin seeds retained Responses branches that outlived the short
// affinity table. An existing observation includes real cache-read usage.
func (e *Engine) RestoreOrigin(r *ir.Request, d Decision, backend string) {
	if r.Previous == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	key := "response:" + scope(r) + "\x00" + r.Previous
	if prior, ok := e.sessions[key]; ok && time.Now().Before(prior.Expires) {
		return
	}
	e.sessions[key] = session{Backend: backend, Tier: d.Tier, Scope: scope(r), Private: d.Private, Expires: time.Now().Add(24 * time.Hour)}
}
func (e *Engine) prior(r *ir.Request) session {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := r.Session
	if r.Previous != "" {
		key = "response:" + scope(r) + "\x00" + r.Previous
	}
	s := e.sessions[key]
	if s.Scope != scope(r) || time.Now().After(s.Expires) {
		return session{}
	}
	return s
}

var secret = regexp.MustCompile("(?i)(-----BEGIN (?:[A-Z]+ )*PRIVATE KEY-----|(?:api[_ -]?key|access[_ -]?token|secret[_ -]?key|password)\\s*[:=]\\s*[\"']?[^\\s\"',}]{6,}|\\b(?:sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9]{16,}|AKIA[A-Z0-9]{16})\\b)")

func sensitive(c *config.Config, r *ir.Request) bool {
	for _, p := range c.PrivatePaths {
		if config.Within(p, r.Cwd) || config.Within(p, r.Repo) {
			return true
		}
	}
	return localSecretMatch(r.SensitiveText)
}
func compatible(m config.Model, r *ir.Request, priv bool) bool {
	return m.Capability() == config.TextGeneration && (!priv || m.Local) && (!r.Vision || m.Vision) && (!r.NeedsTools || m.Tools) && (!r.Reasoning || m.Reasoning) && m.MaxContext >= r.Tokens && r.OutputBudget <= m.MaxContext-r.Tokens
}
func candidates(c *config.Config, r *ir.Request, tier, provider string, priv bool) []string {
	ids := c.Tiers[tier]
	if w := c.WorkType(tier); w != nil {
		ids = nil
		if w.Enabled && w.Capability == config.TextGeneration {
			for _, candidate := range w.Candidates {
				ids = append(ids, candidate.Model)
			}
		}
	}
	if _, ok := c.Models[tier]; ok {
		ids = []string{tier}
	}
	if provider != "" {
		ids = nil
		for id := range c.Models {
			if strings.HasPrefix(id, provider+"/") {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
	}
	var out []string
	for _, id := range ids {
		if m, ok := c.Models[id]; ok && compatible(m, r, priv) {
			out = append(out, id)
		}
	}
	return out
}

type verdict struct {
	Tier       string   `json:"tier"`
	Confidence *float64 `json:"confidence"`
	Reason     string   `json:"reason"`
}

func parse(s string) (verdict, error) {
	var v verdict
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(s)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return v, errors.New("extra JSON")
	}
	switch v.Tier {
	case "trivial", "coding", "reasoning", "large_context", "private":
	default:
		return v, errors.New("unknown tier")
	}
	if v.Confidence == nil || *v.Confidence < 0 || *v.Confidence > 1 || strings.TrimSpace(v.Reason) == "" || len(strings.Fields(v.Reason)) > 12 || secret.MatchString(v.Reason) {
		return v, errors.New("invalid decision")
	}
	return v, nil
}
func (e *Engine) Route(ctx context.Context, c *config.Config, r *ir.Request) Decision {
	return e.route(ctx, c, r, false)
}

// PreviewRules evaluates deterministic routing with no session state or model
// calls. A stage B result with no tier means classification would be required.
func PreviewRules(c *config.Config, r *ir.Request) Decision {
	return New(nil).route(context.Background(), c, r, true)
}

func (e *Engine) route(ctx context.Context, c *config.Config, r *ir.Request, preview bool) (d Decision) {
	if !c.TierFirst() {
		return e.nativeDecision(ctx, c, r, preview)
	}
	start := time.Now()
	defer func() { d.DecisionMS = float64(time.Since(start).Nanoseconds()) / 1e6 }()
	s := e.prior(r)
	tier := ""
	provider := ""
	tag := ""
	local := false
	if strings.Contains(r.Prompt, "@") {
		for _, word := range strings.Fields(r.Prompt) {
			if !strings.HasPrefix(word, "@") {
				continue
			}
			name := strings.TrimPrefix(word, "@")
			if name == "local" || name == "private" {
				local = true
			} else if _, ok := c.Tiers[name]; ok || c.WorkType(name) != nil {
				tag = name
			} else {
				found := false
				for id := range c.Models {
					if strings.HasPrefix(id, name+"/") {
						provider = name
						found = true
						break
					}
				}
				if !found {
					continue
				}
			}
			if !preview {
				r.Strip(word)
			}
		}
	}
	private := e.sensitive(ctx, c, r) || local || r.LocalHistory || r.Model == "private" || s.Private
	d = Decision{Stage: "A", Confidence: 1, Private: private, SchemaValid: true}
	switch {
	case private:
		tier = "private"
		provider = ""
		d.Reason = "Local privacy rule"
	case r.Continuation && s.Backend != "" && r.Tokens <= c.LargeTokens && tag == "" && provider == "" && (r.Model == s.Tier || r.Model == s.Backend || (c.Tiers[r.Model] == nil && c.Models[r.Model].Model == "")):
		tier = s.Tier
		d.Stage = "sticky"
		d.Reason = "Tool continuation"
	case r.Tokens > c.LargeTokens:
		tier = "large_context"
		d.Reason = "Large context threshold"
	case c.Tiers[r.Model] != nil || c.WorkType(r.Model) != nil:
		tier = r.Model
		d.Reason = "Explicit tier"
	case c.Models[r.Model].Model != "":
		tier = r.Model
		d.Reason = "Explicit backend"
	case c.Tiers[tag] != nil || c.WorkType(tag) != nil:
		tier = tag
		d.Reason = "Inline tier"
	case provider != "":
		tier = "default"
		d.Reason = "Inline provider"
	case r.Continuation || (!r.NewHuman && r.Previous != "" && s.Backend != ""):
		d.Stage = "sticky"
		tier = s.Tier
		if tier == "" {
			tier = "default"
		}
		d.Reason = "Tool continuation"
	case !r.NewHuman:
		tier = "default"
		d.Reason = "Non-human continuation"
	default:
		if rule := workRule(c, r); rule != nil {
			tier = rule.Target
			d.Private = tier == "private"
			d.MatchedRule = rule.Name
			d.Reason = "Matched work rule " + rule.Name
			break
		}
		if utility(r) {
			tier = "trivial"
			d.Reason = "Background utility"
			break
		}
		if c.Stickiness == "session" && s.Backend != "" {
			d.Stage = "sticky"
			tier = s.Tier
			d.Reason = "Session affinity"
			break
		}
		d.Stage = "B"
		if preview {
			d.Confidence = 0
			d.SchemaValid = false
			d.Reason = "Automatic classification required"
			d.Chain = []string{}
			return d
		}
		d.Fallback = true
		d.SchemaValid = false
		tier = "default"
		d.Reason = "Decision model unavailable"
		d.Confidence = 0
		guarded, cancel := context.WithTimeout(ctx, time.Duration(c.DecisionTimeout)*time.Millisecond)
		defer cancel()
		for index, id := range c.Decision {
			if guarded.Err() != nil {
				break
			}
			m := c.Models[id]
			if !m.Local {
				e.RemoteDecisions.Add(1)
			}
			d.DecisionBackend = id
			attempt := guarded
			release := func() {}
			if index+1 < len(c.Decision) {
				deadline, _ := guarded.Deadline()
				attempt, release = context.WithTimeout(guarded, time.Until(deadline)/time.Duration(len(c.Decision)-index))
			}
			text, err := e.Client.Classify(attempt, m, r.Prompt, c.DecisionPrompt)
			release()
			if err != nil {
				if guarded.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
					d.Reason = "Decision timeout"
				}
				continue
			}
			v, err := parse(text)
			if err != nil {
				d.Reason = "Invalid decision JSON"
				continue
			}
			d.SchemaValid = true
			d.Confidence = *v.Confidence
			if d.Confidence < c.Confidence {
				d.Reason = "Low decision confidence"
				continue
			}
			tier = v.Tier
			d.Fallback = false
			d.Reason = v.Reason
			if tier == "private" {
				d.Private = true
			}
			break
		}
		if !d.Fallback && !d.Private && s.Backend != "" && s.Cache >= c.CacheTokens && d.Confidence < .92 && !majorJump(s.Tier, tier) {
			tier = s.Tier
			d.Stage = "sticky"
			d.Reason = "Warm prompt cache"
		}
	}
	d.Tier = tier
	d.Chain = candidates(c, r, tier, provider, d.Private)
	if d.Private && r.External {
		d.Chain = nil
		d.Reason = "Private external media blocked"
	}
	if d.Stage == "sticky" && s.Backend != "" && (c.WorkType(tier) == nil || slices.Contains(d.Chain, s.Backend)) && compatible(c.Models[s.Backend], r, d.Private) && c.Models[s.Backend].Model != "" {
		ids := []string{s.Backend}
		for _, id := range d.Chain {
			if id != s.Backend {
				ids = append(ids, id)
			}
		}
		d.Chain = ids
	}
	return d
}

func workRule(c *config.Config, r *ir.Request) *config.Rule {
	if len(c.Rules) == 0 {
		return nil
	}
	if len(r.Messages) == 0 {
		return c.MatchRule(r.Harness, r.Cwd, r.Prompt)
	}
	// Prompt can refer to an older turn when the user supplies only media.
	// Use the current message's text blocks; tool results are never selectors.
	latest := r.Messages[len(r.Messages)-1]
	var text []string
	if latest.Role == "user" {
		for _, b := range latest.Blocks {
			if b.Kind == "text" {
				text = append(text, b.Text)
			}
		}
	}
	return c.MatchRule(r.Harness, r.Cwd, strings.Join(text, "\n"))
}

func utility(r *ir.Request) bool {
	if r.NeedsTools {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(r.Prompt))
	for _, k := range []string{"generate a title", "generate a short title", "give this conversation a title", "summarize this conversation", "summarise this conversation", "write a one-line summary"} {
		if strings.HasPrefix(p, k) {
			return true
		}
	}
	return false
}

// Handoff decides whether signed provider state can be forwarded intact.
func (e *Engine) Handoff(r *ir.Request, to string) bool {
	prior := e.prior(r)
	return prior.Backend != to && (prior.Backend != "" || r.ForeignState)
}

// MetadataReason keeps an unconstrained model reply out of the persistent
// log. test-route still exposes the actual bounded classifier explanation.
func (d Decision) MetadataReason() string {
	if d.Destination == "" && d.Stage == "B" && !d.Fallback {
		switch d.Tier {
		case "coding":
			return "Implementation or debugging"
		case "reasoning":
			return "Analysis or planning"
		case "trivial":
			return "Lightweight task"
		case "large_context":
			return "Long-context task"
		case "private":
			return "Classifier requested local processing"
		}
	}
	return d.Reason
}

func majorJump(from, to string) bool {
	rank := func(s string) int {
		switch s {
		case "trivial":
			return 0
		case "reasoning":
			return 2
		case "large_context":
			return 3
		default:
			return 1
		}
	}
	delta := rank(from) - rank(to)
	return delta > 1 || delta < -1
}
