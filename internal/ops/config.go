package ops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/media"
	"github.com/Helms-AI/harness-router/internal/router"
)

// ConfigInput is the JSON payload accepted by config get|preview|apply|try|verify.
type ConfigInput struct {
	Rules     config.DraftRules `json:"rules"`
	Scope     string            `json:"scope"`
	Revision  string            `json:"revision"`
	WorkTypes []config.WorkType `json:"work_types"`
	Reset     bool              `json:"reset_work_types"`
	Policy    *DecisionInput    `json:"decision_policy"`
	Prompt    string            `json:"prompt"`
	Harness   string            `json:"harness"`
}

// DecisionInput is the decision_policy section of ConfigInput.
type DecisionInput struct {
	WorkTypeMargin *float64                `json:"work_type_margin"`
	Models         []config.DecisionChoice `json:"decision_models"`
	Confidence     *float64                `json:"min_confidence"`
	Timeout        *int                    `json:"decision_timeout_ms"`
}

// PolicyEditWithActivation wraps PolicyEditResult with activation status.
type PolicyEditWithActivation struct {
	config.PolicyEditResult
	Activation config.Activation `json:"activation"`
}

// DecisionPolicyWithActivation wraps DecisionPolicySnapshot with activation status.
type DecisionPolicyWithActivation struct {
	config.DecisionPolicySnapshot
	Activation config.Activation `json:"activation"`
}

// RunConfig executes a config command (get, preview, apply, try, verify) in-process.
func RunConfig(ctx context.Context, home, cwd, verb string, in io.Reader, out io.Writer) error {
	if !slices.Contains([]string{"get", "preview", "apply", "try", "verify"}, verb) {
		return errors.New("usage: harness-router config get|preview|apply|try|verify")
	}
	if f, ok := in.(*os.File); ok && verb == "get" {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			in = strings.NewReader("{}")
		}
	}
	limited := &io.LimitedReader{R: in, N: (1 << 20) + 1}
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	var req *ConfigInput
	if err := dec.Decode(&req); err == io.EOF && verb == "get" {
		req = &ConfigInput{}
	} else if err != nil || req == nil || dec.Decode(new(any)) != io.EOF || limited.N == 0 {
		return errors.New("expected one configuration JSON object of at most 1 MiB")
	}
	if req.Scope == "" {
		req.Scope = "global"
	}
	if req.Scope != "global" && req.Scope != "workspace" {
		return errors.New("scope must be global or workspace")
	}
	resolvedCwd, err := resolveCwd(cwd)
	if err != nil {
		return err
	}
	workspace := ""
	if req.Scope == "workspace" {
		workspace = resolvedCwd
	}
	if err := loadEnvLocked(home); err != nil {
		return errors.New("could not load the local router environment")
	}
	store, err := LoadStore(home)
	if os.IsNotExist(err) {
		store = new(config.Store)
	} else if err != nil {
		return errors.New("could not load router configuration")
	}
	decision, err := store.DecisionPolicyView(home)
	if err != nil {
		return err
	}
	reply := json.NewEncoder(out).Encode
	changes := 0
	for _, present := range []bool{req.WorkTypes != nil, req.Reset, req.Policy != nil, req.Rules != nil} {
		if present {
			changes++
		}
	}
	switch verb {
	case "get":
		if changes != 0 || req.Revision != "" || req.Prompt != "" || req.Harness != "" {
			return errors.New("get accepts only scope")
		}
		work := config.WorkTypeSnapshot{Revision: decision.Revision, WorkTypes: []config.WorkType{}, Models: []config.WorkModelSummary{}}
		if store.Load() != nil {
			work, err = store.WorkTypesFor(home, workspace, resolvedCwd)
			if err != nil {
				return err
			}
		}
		rules, err := store.RulesView(home, req.Scope, resolvedCwd)
		if err != nil {
			return err
		}
		if work.Revision != decision.Revision || rules.Revision != decision.Revision {
			return config.ErrRoutingConflict
		}
		return reply(map[string]any{"scope": req.Scope, "workspace": resolvedCwd, "revision": decision.Revision, "decision": decision, "work": work, "routing": rules})
	case "try":
		if req.Reset || req.Policy != nil || req.Rules != nil || strings.TrimSpace(req.Prompt) == "" || len(req.Prompt) > 65536 || len(req.Harness) > 96 {
			return errors.New("try requires a prompt of at most 64 KiB and accepts only a work-type draft")
		}
		if req.Revision != "" && req.Revision != decision.Revision {
			return config.ErrRoutingConflict
		}
		if !decision.SetupVerified {
			return config.ErrSetupRequired
		}
		var cfg *config.Config
		if req.WorkTypes != nil {
			cfg, err = store.PreviewWorkTypesFor(home, workspace, req.Revision, req.WorkTypes, resolvedCwd)
		} else {
			cfg, err = store.WorkTypePolicy(home, workspace, decision.Revision)
		}
		if err != nil {
			return err
		}
		if !cfg.SetupVerified() {
			return config.ErrSetupRequired
		}
		return tryConfigPrompt(ctx, home, cfg, resolvedCwd, req, reply)
	}
	if changes == 0 || req.Revision == "" || req.Prompt != "" || req.Harness != "" || req.Reset && req.WorkTypes != nil {
		return errors.New("provide a revision and a valid policy draft")
	}
	if req.Rules != nil || changes > 1 {
		if verb != "preview" && verb != "apply" {
			return errors.New("joint drafts support preview or apply")
		}
		var policy *config.DecisionPolicy
		if req.Policy != nil {
			p, err := resolveDecision(store.Load(), req.Policy)
			if err != nil {
				return err
			}
			policy = &p
		}
		client := egress.NewForHome(home)
		defer client.HTTP.CloseIdleConnections()
		result, err := store.EditPolicy(home, req.Scope, resolvedCwd, req.Revision, config.PolicyDraft{Rules: req.Rules, WorkTypes: req.WorkTypes, ResetWorkTypes: req.Reset, Decision: policy}, verb == "apply", func(c *config.Config) error { return router.VerifyDecisionModels(ctx, c, client) }, func() error { return EnsureRouterToken(home) })
		if err != nil {
			return err
		}
		if verb == "apply" {
			return reply(PolicyEditWithActivation{PolicyEditResult: result, Activation: ActivateSaved(ctx, home, result.Revision)})
		}
		return reply(result)
	}
	if req.Policy != nil {
		if workspace != "" {
			return errors.New("decision policy is global")
		}
		return updateDecision(ctx, home, store, verb, decision, req, reply)
	}
	if verb == "verify" {
		return errors.New("verify requires a decision_policy")
	}
	if !decision.SetupVerified {
		return config.ErrSetupRequired
	}
	if verb == "preview" {
		before, err := store.WorkTypesFor(home, workspace, resolvedCwd)
		if err != nil {
			return err
		}
		if before.Revision != req.Revision {
			return config.ErrRoutingConflict
		}
		var next *config.Config
		if req.Reset {
			next, err = store.PreviewWorkTypeReset(home, workspace, req.Revision, resolvedCwd)
		} else {
			next, err = store.PreviewWorkTypesFor(home, workspace, req.Revision, req.WorkTypes, resolvedCwd)
		}
		if err != nil {
			return err
		}
		return reply(map[string]any{"scope": req.Scope, "revision": before.Revision, "valid": true, "before": before.WorkTypes, "after": append([]config.WorkType{}, next.WorkTypes...)})
	}
	var saved config.WorkTypeSnapshot
	if req.Reset {
		saved, err = store.ResetWorkTypesFor(home, workspace, req.Revision, resolvedCwd)
	} else {
		saved, err = store.SaveWorkTypesFor(home, workspace, req.Revision, req.WorkTypes, resolvedCwd)
	}
	if err != nil {
		return err
	}
	return reply(map[string]any{"scope": req.Scope, "revision": saved.Revision, "has_override": saved.HasOverride, "work_types": saved.WorkTypes, "activation": ActivateSaved(ctx, home, saved.Revision)})
}

func tryConfigPrompt(ctx context.Context, home string, cfg *config.Config, cwd string, req *ConfigInput, reply func(any) error) error {
	if cfg.TierFirst() {
		return errors.New("work-type prompt testing requires provider-first routing")
	}
	harness := req.Harness
	if harness == "" {
		harness = "config"
	}
	body, err := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": req.Prompt}}})
	if err != nil {
		return err
	}
	turn, err := ir.Parse("chat", body, harness, cwd, "")
	if err != nil {
		return err
	}
	client := egress.NewForHome(home)
	defer client.HTTP.CloseIdleConnections()
	engine := router.New(client)
	worker := media.New(home)
	defer worker.Close()
	engine.Available = worker.Available
	d := engine.Route(ctx, cfg, turn)
	matched := ""
	for _, rule := range cfg.Rules {
		if rule.Name == d.MatchedRule && (rule.Workspace == "" || config.CanonicalRuleWorkspace(rule.Workspace) == cwd) {
			matched = rule.Name
			break
		}
	}
	return reply(map[string]any{"scope": req.Scope, "destination": d.Destination, "matched_rule": matched, "work_type": d.WorkType, "model": d.SelectedCandidate, "decision_model": d.DecisionBackend, "confidence": d.Confidence, "leading_scores": d.LeadingScores, "reason": d.MetadataReason(), "eligible_models": append([]string{}, d.EligibleModels...)})
}

func updateDecision(ctx context.Context, home string, store *config.Store, verb string, before config.DecisionPolicySnapshot, req *ConfigInput, reply func(any) error) error {
	if req.Revision != before.Revision {
		return config.ErrRoutingConflict
	}
	p, err := resolveDecision(store.Load(), req.Policy)
	if err != nil {
		return err
	}
	client := egress.NewForHome(home)
	defer client.HTTP.CloseIdleConnections()
	verify := func(c *config.Config) error { return router.VerifyDecisionModels(ctx, c, client) }
	if verb == "apply" {
		if err := store.SaveDecisionPolicy(home, req.Revision, p, verify, func() error { return EnsureRouterToken(home) }); err != nil {
			return err
		}
		saved, err := store.DecisionPolicyView(home)
		if err != nil {
			return err
		}
		return reply(DecisionPolicyWithActivation{DecisionPolicySnapshot: saved, Activation: ActivateSaved(ctx, home, saved.Revision)})
	}
	next, err := store.PreviewDecisionPolicy(home, req.Revision, p)
	if err != nil {
		return err
	}
	after := map[string]any{"decision_models": next.Decision, "min_confidence": next.Confidence, "work_type_margin": next.WorkTypeMargin, "decision_timeout_ms": next.DecisionTimeout}
	if verb == "verify" {
		if err := verify(next); err != nil {
			return config.ErrDecisionVerification
		}
		return reply(map[string]any{"scope": "global", "revision": req.Revision, "verified": true, "decision": after})
	}
	return reply(map[string]any{"scope": "global", "revision": req.Revision, "valid": true, "before": before, "after": after})
}

func resolveDecision(base *config.Config, draft *DecisionInput) (config.DecisionPolicy, error) {
	if draft.Confidence == nil || draft.Timeout == nil {
		return config.DecisionPolicy{}, errors.New("decision policy requires min_confidence and decision_timeout_ms")
	}
	p := config.DecisionPolicy{WorkTypeMargin: draft.WorkTypeMargin, MinConfidence: *draft.Confidence, TimeoutMS: *draft.Timeout, Definitions: map[string]config.Model{}}
	for _, choice := range draft.Models {
		id, model, err := choice.Resolve(base)
		if err != nil {
			return config.DecisionPolicy{}, err
		}
		if choice.Provider != "saved" {
			p.Definitions[id] = model
		}
		p.Models = append(p.Models, id)
	}
	return p, nil
}
