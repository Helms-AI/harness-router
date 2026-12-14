package ops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

// RulesSaveWithActivation wraps config.RulesView with activation status.
type RulesSaveWithActivation struct {
	config.RulesView
	Activation config.Activation `json:"activation"`
}

// RunRules executes a rules command (get, schema, preview, apply, reset) in-process.
func RunRules(ctx context.Context, home, cwd, verb string, in io.Reader, out io.Writer) error {
	if config.RuleCommandSchema(verb) == nil {
		return errors.New("usage: harness-router rules get|schema|preview|apply|reset")
	}
	if f, ok := in.(*os.File); ok && (verb == "get" || verb == "schema") {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			in = strings.NewReader("{}")
		}
	}
	req, err := config.ReadRuleCommand(verb, in)
	if err != nil {
		return err
	}
	reply := json.NewEncoder(out).Encode
	if verb == "schema" {
		commands := map[string]any{}
		for _, op := range []string{"get", "preview", "apply", "reset", "schema"} {
			commands[op] = config.RuleCommandSchema(op)
		}
		return reply(map[string]any{"schema_version": 1, "dialect": "https://json-schema.org/draft/2020-12/schema", "rule": config.RuleSchema(), "commands": commands})
	}
	resolvedCwd, err := resolveCwd(cwd)
	if err != nil {
		return errors.New("could not resolve the invoking directory")
	}
	if home == "" {
		home = config.Home()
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
	before, err := store.RulesView(home, req.Scope, resolvedCwd)
	if err != nil {
		return err
	}
	if verb == "get" {
		return reply(before)
	}
	if store.Load() == nil || !store.Load().SetupVerified() {
		return config.ErrSetupRequired
	}
	if req.Revision != before.Revision {
		return config.ErrRoutingConflict
	}
	if verb == "preview" {
		after, candidate, err := store.PreviewRuleEdits(home, req.Scope, resolvedCwd, req.Revision, req.Rules)
		if err != nil {
			return err
		}
		result := map[string]any{"scope": req.Scope, "revision": after.Revision, "valid": true, "before": before.Rules, "after": after.Rules, "has_override": after.HasOverride, "diagnostics": after.Diagnostics}
		if req.Prompt != "" {
			if strings.TrimSpace(req.Prompt) == "" {
				return errors.New("sample prompt must contain text")
			}
			harness := req.Harness
			if harness == "" {
				harness = "unknown"
			}
			body, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": req.Prompt}}})
			turn, err := ir.Parse("chat", body, harness, resolvedCwd, "")
			if err != nil {
				return errors.New("invalid sample prompt")
			}
			d := router.PreviewRules(candidate, turn)
			// A selector rooted at a parent directory can match this turn even
			// when its rule is outside the editor's view.
			matched := ""
			for _, r := range after.Rules {
				if r.Name == d.MatchedRule {
					matched = r.Name
					break
				}
			}
			result["decision"] = map[string]any{"stage": d.Stage, "destination": d.Destination, "private": d.Private, "matched_rule": matched, "eligible_models": d.EligibleModels, "worker_readiness": d.WorkerReadiness, "reason": d.Reason}
		}
		return reply(result)
	}
	var saved config.RulesView
	if verb == "reset" && req.ID != "" {
		saved, err = store.ResetRuleEdit(home, req.Scope, resolvedCwd, req.Revision, req.ID)
	} else {
		saved, err = store.SaveRuleEdits(home, req.Scope, resolvedCwd, req.Revision, req.Rules, verb == "reset")
	}
	if err != nil {
		return err
	}
	return reply(RulesSaveWithActivation{RulesView: saved, Activation: ActivateSaved(ctx, home, saved.Revision)})
}
