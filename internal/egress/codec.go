package egress

import (
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"strings"
)

type O = ir.Object

func Wire(m config.Model) string {
	if m.Protocol == "ollama" {
		return "chat"
	}
	return m.Protocol
}
func pathFor(p, model string, stream bool) string {
	switch p {
	case "anthropic":
		return "/v1/messages"
	case "responses":
		return "/v1/responses"
	case "gemini":
		suffix := ":generateContent"
		if stream {
			suffix = ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + strings.TrimPrefix(model, "models/") + suffix
	}
	return "/v1/chat/completions"
}
func endpoint(base, path string) string {
	base = strings.TrimRight(base, "/")
	for _, v := range []string{"/v1", "/v1beta"} {
		if strings.HasSuffix(base, v) && strings.HasPrefix(path, v+"/") {
			return base + strings.TrimPrefix(path, v)
		}
	}
	return base + path
}
func clone(o O) O {
	n := O{}
	for k, v := range o {
		n[k] = v
	}
	return n
}
func media(b ir.Block) (string, string, string) {
	if strings.HasPrefix(b.URL, "data:") {
		h, v, _ := strings.Cut(b.URL, ",")
		return strings.TrimSuffix(strings.TrimPrefix(h, "data:"), ";base64"), v, ""
	}
	return b.Mime, b.Data, b.URL
}
func Encode(r *ir.Request, m config.Model, handoff bool) (O, error) {
	if m.Capability() != config.TextGeneration {
		return nil, fmt.Errorf("backend does not support text generation")
	}
	p := Wire(m)
	if p == r.Protocol && !handoff {
		o := clone(r.Raw)
		if p != "gemini" {
			o["model"] = m.Model
		}
		return o, nil
	}
	o := O{"model": m.Model, "stream": r.Stream}
	if p == "gemini" {
		o = O{}
	}
	for _, k := range []string{"temperature", "top_p"} {
		if v := r.Raw[k]; v != nil && p != "gemini" {
			o[k] = v
		}
	}
	limit := 0
	for _, k := range []string{"max_tokens", "max_output_tokens", "max_completion_tokens"} {
		if n := ir.Num(r.Raw[k]); n > 0 {
			limit = n
		}
	}
	if n := ir.Num(ir.Obj(r.Raw["generationConfig"])["maxOutputTokens"]); n > 0 {
		limit = n
	}
	if p == "anthropic" && limit == 0 {
		limit = 4096
	}
	if limit > 0 {
		switch p {
		case "responses":
			o["max_output_tokens"] = limit
		case "gemini":
			o["generationConfig"] = O{"maxOutputTokens": limit}
		default:
			o["max_tokens"] = limit
		}
	}
	var messages, systems, tools []any
	names := map[string]string{}
	idsByName := map[string][]string{}
	callNumber := 0
	for _, msg := range r.Messages {
		var parts, calls []any
		role := msg.Role
		for _, b := range msg.Blocks {
			if b.Kind == "call" {
				if b.ID == "" {
					b.ID = fmt.Sprintf("call_%d", callNumber)
				}
				callNumber++
				names[b.ID] = b.Name
				idsByName[b.Name] = append(idsByName[b.Name], b.ID)
			}
			if b.Kind == "result" && b.ID == "" {
				ids := idsByName[b.Name]
				if len(ids) > 0 {
					b.ID = ids[0]
					idsByName[b.Name] = ids[1:]
				}
			}
			if b.Kind == "result" && b.Name == "" {
				b.Name = names[b.ID]
			}
			if role == "system" && (p == "gemini" || p == "anthropic") {
				if b.Kind == "text" {
					if p == "gemini" {
						systems = append(systems, O{"text": b.Text})
					} else {
						systems = append(systems, O{"type": "text", "text": b.Text})
					}
				}
				continue
			}
			var part O
			switch b.Kind {
			case "text":
				switch p {
				case "gemini":
					part = O{"text": b.Text}
				case "responses":
					k := "input_text"
					if role == "assistant" {
						k = "output_text"
					}
					part = O{"type": k, "text": b.Text}
				default:
					part = O{"type": "text", "text": b.Text}
				}
			case "image", "document":
				mime, data, u := media(b)
				switch p {
				case "gemini":
					if u != "" {
						part = O{"fileData": O{"fileUri": u, "mimeType": mime}}
					} else {
						part = O{"inlineData": O{"data": data, "mimeType": mime}}
					}
				case "anthropic":
					src := O{"type": "base64", "data": data, "media_type": mime}
					if u != "" {
						src = O{"type": "url", "url": u}
					}
					part = O{"type": b.Kind, "source": src}
				default:
					if u == "" {
						u = "data:" + mime + ";base64," + data
					}
					if p == "chat" {
						part = O{"type": "image_url", "image_url": O{"url": u}}
					} else {
						part = O{"type": "input_image", "image_url": u}
					}
				}
			case "call":
				switch p {
				case "gemini":
					part = O{"functionCall": O{"name": b.Name, "args": b.Args, "id": b.ID}}
				case "anthropic":
					part = O{"type": "tool_use", "name": b.Name, "id": b.ID, "input": b.Args}
				case "responses":
					messages = append(messages, O{"type": "function_call", "name": b.Name, "call_id": b.ID, "arguments": ir.JSON(b.Args)})
				default:
					calls = append(calls, O{"type": "function", "id": b.ID, "function": O{"name": b.Name, "arguments": ir.JSON(b.Args)}})
				}
			case "result":
				switch p {
				case "gemini":
					part = O{"functionResponse": O{"name": b.Name, "id": b.ID, "response": O{"output": b.Text}}}
				case "anthropic":
					part = O{"type": "tool_result", "tool_use_id": b.ID, "content": b.Text}
				case "responses":
					messages = append(messages, O{"type": "function_call_output", "call_id": b.ID, "output": b.Text})
				default:
					messages = append(messages, O{"role": "tool", "content": b.Text, "tool_call_id": b.ID})
				}
			}
			if part != nil {
				parts = append(parts, part)
			}
		}
		if len(parts) == 0 && len(calls) == 0 {
			continue
		}
		if p == "gemini" {
			if role == "assistant" {
				role = "model"
			}
			messages = append(messages, O{"role": role, "parts": parts})
		} else {
			m := O{"role": role, "content": parts}
			if p == "chat" && len(parts) == 1 && ir.Str(ir.Obj(parts[0])["type"]) == "text" {
				m["content"] = ir.Obj(parts[0])["text"]
			}
			if p == "responses" && role == "assistant" && len(parts) == 1 && ir.Obj(parts[0])["type"] == "output_text" {
				m["content"] = ir.Obj(parts[0])["text"]
			}
			if len(calls) > 0 {
				m["tool_calls"] = calls
			}
			messages = append(messages, m)
		}
	}
	for _, t := range r.Tools {
		schema := t.Schema
		if schema == nil {
			schema = O{"type": "object", "properties": O{}}
		}
		f := O{"name": t.Name, "description": t.Description, "parameters": schema}
		switch p {
		case "anthropic":
			delete(f, "parameters")
			f["input_schema"] = schema
		case "gemini":
			delete(f, "parameters")
			f["parametersJsonSchema"] = schema
		case "responses":
			f["type"] = "function"
		case "chat":
			f = O{"type": "function", "function": f}
		}
		tools = append(tools, f)
	}
	switch p {
	case "chat", "anthropic":
		o["messages"] = messages
		if len(systems) > 0 {
			o["system"] = systems
		}
	case "responses":
		o["input"] = messages
	case "gemini":
		o["contents"] = messages
		if len(systems) > 0 {
			o["systemInstruction"] = O{"parts": systems}
		}
		if len(tools) > 0 {
			tools = []any{O{"functionDeclarations": tools}}
		}
	default:
		return nil, fmt.Errorf("unsupported protocol %s", p)
	}
	if len(tools) > 0 {
		o["tools"] = tools
		transferToolChoice(r.Raw, o, p)
	}
	transferSampling(r.Raw, o, p)
	return o, nil
}

func transferSampling(in, out O, p string) {
	gen := ir.Obj(in["generationConfig"])
	t := in["temperature"]
	if t == nil {
		t = gen["temperature"]
	}
	top := in["top_p"]
	if top == nil {
		top = gen["topP"]
	}
	stop := in["stop"]
	if stop == nil {
		stop = in["stop_sequences"]
	}
	if stop == nil {
		stop = gen["stopSequences"]
	}
	if v, ok := stop.(string); ok {
		stop = []string{v}
	}
	if p == "gemini" {
		g := ir.Obj(out["generationConfig"])
		if g == nil {
			g = O{}
		}
		if t != nil {
			g["temperature"] = t
		}
		if top != nil {
			g["topP"] = top
		}
		if stop != nil {
			g["stopSequences"] = stop
		}
		if len(g) > 0 {
			out["generationConfig"] = g
		}
		return
	}
	if t != nil {
		out["temperature"] = t
	}
	if top != nil {
		out["top_p"] = top
	}
	if stop != nil {
		switch p {
		case "chat":
			out["stop"] = stop
		case "anthropic":
			out["stop_sequences"] = stop
		}
	}
}
func transferToolChoice(in, out O, p string) {
	choice := in["tool_choice"]
	kind := ir.Str(choice)
	v := ir.Obj(choice)
	name := ir.Str(v["name"])
	if name == "" {
		name = ir.Str(ir.Obj(v["function"])["name"])
	}
	if kind == "" {
		kind = ir.Str(v["type"])
	}
	if fc := ir.Obj(ir.Obj(in["toolConfig"])["functionCallingConfig"]); fc != nil {
		kind = strings.ToLower(ir.Str(fc["mode"]))
		names := ir.List(fc["allowedFunctionNames"])
		if len(names) == 1 {
			name = ir.Str(names[0])
		}
	}
	if kind == "any" {
		kind = "required"
	}
	if kind == "" && name == "" {
		return
	}
	switch p {
	case "chat", "responses":
		if name != "" {
			if p == "chat" {
				out["tool_choice"] = O{"type": "function", "function": O{"name": name}}
			} else {
				out["tool_choice"] = O{"type": "function", "name": name}
			}
		} else {
			out["tool_choice"] = kind
		}
	case "anthropic":
		if name != "" {
			out["tool_choice"] = O{"type": "tool", "name": name}
		} else {
			if kind == "required" {
				kind = "any"
			}
			out["tool_choice"] = O{"type": kind}
		}
	case "gemini":
		mode := strings.ToUpper(kind)
		if mode == "REQUIRED" || name != "" {
			mode = "ANY"
		}
		fc := O{"mode": mode}
		if name != "" {
			fc["allowedFunctionNames"] = []string{name}
		}
		out["toolConfig"] = O{"functionCallingConfig": fc}
	}
}
