package sessions

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

type claudeConversation struct {
	p             *nativeProcess
	id, dir, mode string
}

func (c *claudeConversation) ID() string { return c.id }
func (c *claudeConversation) Close()     { c.p.close() }
func nativeUUID() string {
	var x [16]byte
	if _, err := rand.Read(x[:]); err != nil {
		panic(err)
	}
	x[6] = x[6]&15 | 64
	x[8] = x[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", x[:4], x[4:6], x[6:8], x[8:10], x[10:])
}
func openClaude(parent context.Context, spec Spec) (Conversation, error) {
	tools := "Read,Grep,Glob"
	if spec.Mode == "isolated" {
		tools += ",Edit,Write"
	}
	// Manual mode permits ordinary file reads without asking. Route every
	// enabled tool through this session's controller and limit file access to
	// its single working directory even if the native profile has allow rules.
	const permissions = `{"permissions":{"ask":["Read","Grep","Glob","Edit","Write"],"blockReadsOutsideWorkingDirectories":true,"blockWritesOutsideWorkingDirectories":true}}`
	args := []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--permission-prompts", "host", "--permission-prompt-tool", "stdio", "--permission-mode", "manual", "--restricted", "--safe-mode", "--strict-mcp-config", "--settings", permissions, "--tools", tools}
	id := spec.NativeID
	if id == "" {
		id = nativeUUID()
		args = append(args, "--session-id", id)
	} else {
		args = append(args, "--resume", id)
	}
	if spec.Target.Model != "" {
		args = append(args, "--model", spec.Target.Model)
	}
	p, err := launch(spec, args...)
	if err != nil {
		return nil, err
	}
	c := &claudeConversation{p: p, id: id, dir: spec.Directory, mode: spec.Mode}
	nonce := identifier("init")
	err = p.send(object{"type": "control_request", "request_id": nonce, "request": object{"subtype": "initialize", "hooks": object{}}})
	ctx, cancel := startup(parent)
	defer cancel()
	for err == nil {
		var v object
		v, err = p.recv(ctx)
		if err != nil {
			break
		}
		if str(v, "type") == "control_response" && str(v, "response", "request_id") == nonce {
			if str(v, "response", "subtype") != "success" {
				err = errors.New("Claude rejected the session handshake")
				break
			}
			return c, nil
		}
	}
	p.close()
	return nil, err
}
func (c *claudeConversation) Run(ctx context.Context, prompt string, h Hooks) (Completion, error) {
	if err := c.p.send(object{"type": "user", "message": object{"role": "user", "content": prompt}, "parent_tool_use_id": nil, "session_id": c.id}); err != nil {
		return Completion{}, err
	}
	var model, assistantText string
	for {
		v, err := c.p.recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				_ = c.p.send(object{"type": "control_request", "request_id": identifier("stop"), "request": object{"subtype": "interrupt"}})
			}
			return Completion{}, err
		}
		if id := str(v, "session_id"); id != "" && id != c.id {
			return Completion{}, errors.New("Claude returned an unexpected native session ID")
		}
		switch str(v, "type") {
		case "system":
			if str(v, "subtype") == "init" {
				model = str(v, "model")
			}
		case "stream_event":
			ev := obj(v, "event")
			switch str(ev, "type") {
			case "content_block_delta":
				if str(ev, "delta", "type") == "text_delta" {
					h.Emit("delta", str(ev, "delta", "text"))
				}
			case "content_block_start":
				if str(ev, "content_block", "type") == "tool_use" {
					h.Emit("tool", str(ev, "content_block", "name"))
				}
			}
		case "assistant":
			var b strings.Builder
			for _, x := range list(v, "message", "content") {
				part, _ := x.(map[string]any)
				if str(part, "type") == "text" {
					appendFinal(&b, str(part, "text"))
				}
			}
			if b.Len() > 0 {
				assistantText = b.String()
			}
			if s := str(v, "message", "model"); s != "" {
				model = s
			}
		case "control_request":
			if err = c.respond(ctx, v, h); err != nil {
				return Completion{}, err
			}
		case "result":
			if str(v, "session_id") != c.id {
				return Completion{}, errors.New("Claude did not confirm the native session ID")
			}
			if str(v, "subtype") != "success" || v["is_error"] == true {
				return Completion{}, errors.New("Claude reported a failed native turn")
			}
			text := str(v, "result")
			if text == "" {
				text = assistantText
			}
			result := Completion{Final: text, Model: model}
			u := obj(v, "usage")
			in, out := num(u, "input_tokens"), num(u, "output_tokens")
			if in != nil || out != nil {
				result.Usage = &Usage{InputTokens: in, OutputTokens: out}
			}
			return result, nil
		}
	}
}
func (c *claudeConversation) respond(ctx context.Context, v object, h Hooks) error {
	req := obj(v, "request")
	tool := str(req, "tool_name")
	input := obj(req, "input")
	out := object{"behavior": "deny", "message": "Outside the managed session's permission scope"}
	if str(req, "subtype") == "can_use_tool" {
		path := str(input, "file_path")
		if path == "" {
			path = str(input, "path")
		}
		if path == "" {
			path = c.dir
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.dir, path)
		}
		safe := boundedPath(c.dir, path)
		isRead := tool == "Read" || tool == "Grep" || tool == "Glob"
		isWrite := c.mode == "isolated" && (tool == "Edit" || tool == "Write")
		if safe && (isRead || isWrite) && h.Approve(ctx, tool+" "+filepath.Clean(path)) {
			out = object{"behavior": "allow", "updatedInput": input}
		}
	}
	return c.p.send(object{"type": "control_response", "response": object{"subtype": "success", "request_id": str(v, "request_id"), "response": out}})
}

func boundedPath(root, path string) bool {
	if !inside(root, path) {
		return false
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		resolved, err := filepath.EvalSymlinks(p)
		if err == nil {
			return inside(root, resolved)
		}
		if p == root || p == filepath.Dir(p) {
			return false
		}
	}
}
