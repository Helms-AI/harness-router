package sessions

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

type codexConversation struct {
	lastTurn  string
	lastUsage *Usage
	rpc
	id, model, dir, mode string
}

func (c *codexConversation) ID() string { return c.id }
func (c *codexConversation) Close()     { c.p.close() }

func openCodex(parent context.Context, spec Spec) (Conversation, error) {
	// The macOS sandbox helper re-execs the installed CLI. Resolve its real
	// path so a symlink in a user's bin directory need not be granted access.
	exe, err := filepath.EvalSymlinks(spec.Target.Executable)
	if err != nil {
		return nil, fmt.Errorf("%w: Codex executable is unavailable", ErrUnavailable)
	}
	spec.Target.Executable = exe
	p, err := launch(spec, "app-server", "--listen", "stdio://", "-c", "features.hooks=false", "-c", "features.apps=false")
	if err != nil {
		return nil, err
	}
	c := &codexConversation{rpc: rpc{p: p}, dir: spec.Directory, mode: spec.Mode}
	ctx, cancel := startup(parent)
	defer cancel()
	fail := func(e error) (Conversation, error) { c.Close(); return nil, e }
	_, err = c.call(ctx, "initialize", object{"clientInfo": object{"name": "harness_router", "title": "Harness Router", "version": "1"}}, nil)
	if err != nil {
		return fail(err)
	}
	if err = c.notify("initialized", object{}); err != nil {
		return fail(err)
	}
	opts, err := c.call(ctx, "config/read", object{"cwd": spec.Directory, "includeLayers": false}, nil)
	if err != nil {
		return fail(err)
	}
	access := "read"
	if spec.Mode == "isolated" {
		access = "write"
	}
	files := object{":minimal": "read", spec.Directory: access, exe: "read"}
	cfg := object{"default_permissions": "harness_router", "permissions": object{"harness_router": object{"filesystem": files}}, "features.hooks": false, "features.apps": false, "web_search": "disabled"}
	// Nested maps preserve literal server IDs (including dots) and merge the
	// disabled bit with each server's existing validated transport settings.
	for _, family := range []string{"mcp_servers", "plugins"} {
		disabled := object{}
		for name := range obj(opts, "config", family) {
			disabled[name] = object{"enabled": false}
		}
		cfg[family] = disabled
	}
	params := object{"cwd": spec.Directory, "approvalPolicy": "on-request", "config": cfg}
	if spec.Target.Model != "" {
		params["model"] = spec.Target.Model
	}
	method := "thread/start"
	if spec.NativeID != "" {
		method = "thread/resume"
		params["threadId"] = spec.NativeID
		params["excludeTurns"] = true
	}
	out, err := c.call(ctx, method, params, nil)
	if err != nil {
		return fail(err)
	}
	if spec.NativeID == "" {
		zero := int64(0)
		c.lastUsage = &Usage{InputTokens: &zero, OutputTokens: &zero}
	}
	c.id = str(out, "thread", "id")
	c.model = str(out, "model")
	if c.id == "" || spec.NativeID != "" && c.id != spec.NativeID {
		return fail(errors.New("native Codex thread identity was not confirmed"))
	}
	return c, nil
}

func (c *codexConversation) Run(ctx context.Context, prompt string, h Hooks) (Completion, error) {
	var turnID, final string
	var fallback strings.Builder
	observed := map[string]*Usage{}
	model := c.model
	var done bool
	var terminal error
	handle := func(v object) error {
		method := str(v, "method")
		args := obj(v, "params")
		if tid := str(args, "threadId"); tid != "" && tid != c.id {
			return nil
		}
		if method == "thread/tokenUsage/updated" {
			id := str(args, "turnId")
			total := obj(args, "tokenUsage", "total")
			u := &Usage{InputTokens: num(total, "inputTokens"), OutputTokens: num(total, "outputTokens")}
			if id != "" && u.InputTokens != nil && u.OutputTokens != nil {
				if id == c.lastTurn {
					c.lastUsage = u
				} else {
					observed[id] = u
				}
			}
			return nil
		}
		if tid := str(args, "turnId"); turnID != "" && tid != "" && tid != turnID {
			return nil
		}
		if v["id"] != nil && method != "" {
			return c.respond(ctx, v, h)
		}
		switch method {
		case "model/rerouted":
			if actual := str(args, "toModel"); actual != "" {
				model = actual
			}
		case "turn/started":
			turnID = str(args, "turn", "id")
		case "item/agentMessage/delta":
			delta := str(args, "delta")
			appendFinal(&fallback, delta)
			h.Emit("delta", delta)
		case "item/started", "item/completed":
			item := obj(args, "item")
			kind := str(item, "type")
			if kind == "agentMessage" && method == "item/completed" {
				text := str(item, "text")
				if text != "" && (str(item, "phase") != "commentary" || final == "") {
					final = text
				}
			} else if kind != "agentMessage" && kind != "userMessage" && kind != "" {
				h.Emit("tool", kind+" "+strings.TrimPrefix(method, "item/"))
			}
		case "turn/completed":
			t := obj(args, "turn")
			if turnID != "" && str(t, "id") != turnID {
				return nil
			}
			done = true
			switch str(t, "status") {
			case "completed":
			case "interrupted":
				terminal = context.Canceled
			default:
				terminal = errors.New("Codex reported a failed turn")
			}
		}
		return nil
	}
	res, err := c.call(ctx, "turn/start", object{"threadId": c.id, "input": []object{{"type": "text", "text": prompt}}}, handle)
	if err == nil {
		if id := str(res, "turn", "id"); id != "" {
			turnID = id
		}
		for !done {
			var v object
			v, err = c.p.recv(ctx)
			if err != nil {
				break
			}
			if err = handle(v); err != nil {
				break
			}
		}
	}
	if ctx.Err() != nil && turnID != "" {
		c.p.next++
		_ = c.write(object{"id": c.p.next, "method": "turn/interrupt", "params": object{"threadId": c.id, "turnId": turnID}})
	}
	if err != nil {
		return Completion{}, err
	}
	if terminal != nil {
		return Completion{}, terminal
	}
	if final == "" {
		final = fallback.String()
	}
	var usage *Usage
	now := observed[turnID]
	if prev := c.lastUsage; now != nil && prev != nil {
		in, out := *now.InputTokens-*prev.InputTokens, *now.OutputTokens-*prev.OutputTokens
		if in >= 0 && out >= 0 {
			usage = &Usage{InputTokens: &in, OutputTokens: &out}
		}
	}
	c.lastTurn, c.lastUsage = turnID, now
	return Completion{Final: final, Model: model, Usage: usage}, nil
}

func (c *codexConversation) respond(ctx context.Context, v object, h Hooks) error {
	method := str(v, "method")
	params := obj(v, "params")
	var result object
	switch method {
	case "item/commandExecution/requestApproval":
		// An escalation can leave the filesystem/network sandbox. Keep the
		// original read-only or isolated policy in force even for an operator.
		h.Emit("activity", "Command requires permissions outside the managed session")
		result = object{"decision": "decline"}
	case "item/fileChange/requestApproval":
		root := str(params, "grantRoot")
		choice := "decline"
		if c.mode == "isolated" && filepath.IsAbs(root) && inside(c.dir, root) && h.Approve(ctx, "Allow native file change within this isolated worktree?") {
			choice = "accept"
		}
		result = object{"decision": choice}
	case "item/permissions/requestApproval":
		result = object{"permissions": object{}, "scope": "turn"}
	case "mcpServer/elicitation/request":
		result = object{"action": "decline"}
	default:
		return c.unsupported(v)
	}
	return c.write(object{"id": v["id"], "result": result})
}
