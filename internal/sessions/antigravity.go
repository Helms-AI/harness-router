package sessions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type antigravityConversation struct {
	rpc
	id, model, mode, dir string
	lastUsage            *Usage
}

func (c *antigravityConversation) ID() string { return c.id }
func (c *antigravityConversation) Close()     { c.p.close() }
func openAntigravity(parent context.Context, spec Spec) (Conversation, error) {
	if spec.Target.Model == "" {
		return nil, fmt.Errorf("%w: select an entitled Antigravity model", ErrUnavailable)
	}
	p, err := launch(spec, "acp", "--sandbox", "--disable-telemetry")
	if err != nil {
		return nil, err
	}
	c := &antigravityConversation{rpc: rpc{p: p, jsonrpc: true}, mode: spec.Mode, dir: spec.Directory}
	ctx, cancel := startup(parent)
	defer cancel()
	fail := func(e error) (Conversation, error) { p.close(); return nil, e }
	out, err := c.call(ctx, "initialize", object{"protocolVersion": 1, "clientCapabilities": object{}, "clientInfo": object{"name": "harness-router", "version": "1"}}, nil)
	if err != nil {
		return fail(err)
	}
	if fmt.Sprint(out["protocolVersion"]) != "1" {
		return fail(errors.New("Antigravity ACP protocol version unsupported"))
	}
	params := object{"cwd": spec.Directory, "mcpServers": []object{}}
	method := "session/new"
	if spec.NativeID == "" {
		c.lastUsage = zeroUsage()
	} else {
		if at(out, "agentCapabilities", "loadSession") != true {
			return fail(fmt.Errorf("%w: this Antigravity version cannot resume native sessions", ErrUnavailable))
		}
		params["sessionId"] = spec.NativeID
		method = "session/load"
	}
	state, err := c.call(ctx, method, params, nil)
	if err != nil {
		return fail(err)
	}
	// ACP load may omit the ID. An explicit response must match the requested session.
	c.id = str(state, "sessionId")
	if spec.NativeID != "" {
		if _, present := state["sessionId"]; present && c.id != spec.NativeID {
			return fail(fmt.Errorf("%w: Antigravity resumed a different session", ErrUnavailable))
		}
		c.id = spec.NativeID
	}
	if c.id == "" {
		return fail(errors.New("Antigravity did not confirm a session ID"))
	}
	if err = c.configure(ctx, state, spec.Target.Model); err != nil {
		return fail(err)
	}
	return c, nil
}
func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '-' || r == '_' || r == '(' || r == ')' }), "-"))
}

type acpOption struct{ ID, Value, Current string }

func findOption(state object, category string, term string) (acpOption, bool) {
	for _, raw := range list(state, "configOptions") {
		o, _ := raw.(map[string]any)
		if str(o, "category") != category && str(o, "id") != category && normalize(str(o, "name")) != category {
			continue
		}
		var find func([]any) (string, bool)
		find = func(entries []any) (string, bool) {
			for _, raw := range entries {
				v, _ := raw.(map[string]any)
				if nested := list(v, "options"); len(nested) > 0 {
					if value, ok := find(nested); ok {
						return value, true
					}
				}
				value := str(v, "value")
				if value != "" && (normalize(value) == normalize(term) || normalize(str(v, "name")) == normalize(term)) {
					return value, true
				}
			}
			return "", false
		}
		if value, ok := find(list(o, "options")); ok {
			return acpOption{str(o, "id"), value, str(o, "currentValue")}, true
		}
	}
	return acpOption{}, false
}
func (c *antigravityConversation) selectOption(ctx context.Context, op acpOption) error {
	if op.Value == op.Current {
		return nil
	}
	out, err := c.call(ctx, "session/set_config_option", object{"sessionId": c.id, "configId": op.ID, "value": op.Value}, nil)
	if err != nil {
		return err
	}
	for _, raw := range list(out, "configOptions") {
		v, _ := raw.(map[string]any)
		if str(v, "id") == op.ID && str(v, "currentValue") == op.Value {
			return nil
		}
	}
	return fmt.Errorf("%w: Antigravity did not confirm the selected session option", ErrUnavailable)
}
func (c *antigravityConversation) configure(ctx context.Context, state object, wanted string) error {
	if option, ok := findOption(state, "model", wanted); ok {
		if err := c.selectOption(ctx, option); err != nil {
			return err
		}
		c.model = option.Value
		return nil
	}
	// Some Antigravity versions expose the model and effort as separate ACP pickers.
	family, effort := wanted, ""
	codes := map[string]string{"-xhigh": "extra", "-extra": "extra", "-high": "high", "-medium": "medium", "-low": "low", "-max": "max"}
	keys := make([]string, 0, len(codes))
	for k := range codes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, suffix := range keys {
		if strings.HasSuffix(wanted, suffix) {
			family = strings.TrimSuffix(wanted, suffix)
			effort = codes[suffix]
			break
		}
	}
	if effort != "" {
		model, ok := findOption(state, "model", family)
		for _, category := range []string{"thought_level", "thinking-level", "effort", "thinking_level"} {
			if level, found := findOption(state, category, effort); ok && found {
				if err := c.selectOption(ctx, model); err != nil {
					return err
				}
				if err := c.selectOption(ctx, level); err != nil {
					return err
				}
				c.model = wanted
				return nil
			}
		}
	}
	for _, raw := range list(state, "models", "availableModels") {
		m, _ := raw.(map[string]any)
		if str(m, "modelId") == wanted {
			if str(state, "models", "currentModelId") != wanted {
				if _, err := c.call(ctx, "session/set_model", object{"sessionId": c.id, "modelId": wanted}, nil); err != nil {
					return err
				}
			}
			c.model = wanted
			return nil
		}
	}
	return fmt.Errorf("%w: the selected model or effort is unavailable in this Antigravity session", ErrUnavailable)
}
func (c *antigravityConversation) Run(ctx context.Context, prompt string, h Hooks) (Completion, error) {
	var final strings.Builder
	handle := func(v object) error {
		method := str(v, "method")
		params := obj(v, "params")
		if str(params, "sessionId") != "" && str(params, "sessionId") != c.id {
			if v["id"] != nil {
				return c.unsupported(v)
			}
			return nil
		}
		switch method {
		case "session/update":
			u := obj(params, "update")
			switch str(u, "sessionUpdate") {
			case "agent_message_chunk":
				if str(u, "content", "type") == "text" {
					txt := str(u, "content", "text")
					h.Emit("delta", txt)
					appendFinal(&final, txt)
				}
			case "tool_call", "tool_call_update":
				h.Emit("tool", safeMessage(str(u, "title")+" "+str(u, "status")))
			}
		case "session/request_permission":
			action := obj(params, "toolCall")
			kind := str(action, "kind")
			safe := kind == "read" || kind == "search" || kind == "think"
			if c.mode == "isolated" && (kind == "edit" || kind == "delete" || kind == "move" || kind == "execute") {
				safe = true
			}
			for _, raw := range list(action, "locations") {
				loc, _ := raw.(map[string]any)
				path := str(loc, "path")
				if path == "" || !boundedPath(c.dir, path) {
					safe = false
				}
			}
			id := ""
			for _, raw := range list(params, "options") {
				o, _ := raw.(map[string]any)
				if str(o, "kind") == "allow_once" {
					id = str(o, "optionId")
					break
				}
			}
			outcome := object{"outcome": "cancelled"}
			if safe && id != "" && h.Approve(ctx, safeMessage(str(action, "title"))) {
				outcome = object{"outcome": "selected", "optionId": id}
			}
			return c.write(object{"id": v["id"], "result": object{"outcome": outcome}})
		default:
			if v["id"] != nil {
				return c.unsupported(v)
			}
		}
		return nil
	}
	before := generationCursor(ctx, c.id)
	res, err := c.call(ctx, "session/prompt", object{"sessionId": c.id, "prompt": []object{{"type": "text", "text": prompt}}}, handle)
	if ctx.Err() != nil {
		_ = c.notify("session/cancel", object{"sessionId": c.id})
	}
	if err != nil {
		return Completion{}, err
	}
	switch str(res, "stopReason") {
	case "end_turn":
	case "cancelled":
		return Completion{}, context.Canceled
	default:
		return Completion{}, errors.New("Antigravity ended the turn before its final answer")
	}
	now := acpUsage(obj(res, "usage"))
	usage := usageDelta(now, c.lastUsage)
	c.lastUsage = now
	return Completion{Final: final.String(), Model: c.model, Usage: before.complete(ctx, usage)}, nil
}
