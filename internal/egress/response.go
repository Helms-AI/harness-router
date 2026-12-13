package egress

import (
	"encoding/json"
	"errors"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"strconv"
	"strings"
	"time"
)

type Usage struct{ Input, Cache, Output int }

func (u *Usage) Merge(v Usage) {
	if v.Input > 0 {
		u.Input = v.Input
	}
	if v.Output > 0 {
		u.Output = v.Output
	}
	if v.Cache > 0 {
		u.Cache = v.Cache
	}
}
func usage(o O) Usage {
	u := ir.Obj(o["usage"])
	if u == nil {
		u = ir.Obj(o["usageMetadata"])
	}
	n := ir.Num(u["input_tokens"])
	if n == 0 {
		n = ir.Num(u["prompt_tokens"])
	}
	if n == 0 {
		n = ir.Num(u["promptTokenCount"])
	}
	cache := ir.Num(u["cache_read_input_tokens"])
	n += cache + ir.Num(u["cache_creation_input_tokens"])
	if cache == 0 {
		for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
			cache += ir.Num(ir.Obj(u[k])["cached_tokens"])
		}
	}
	if cache == 0 {
		cache = ir.Num(u["cachedContentTokenCount"])
	}
	out := ir.Num(u["output_tokens"])
	if out == 0 {
		out = ir.Num(u["completion_tokens"])
	}
	if out == 0 {
		out = ir.Num(u["candidatesTokenCount"]) + ir.Num(u["thoughtsTokenCount"])
	}
	return Usage{max(0, n), min(max(0, cache), max(n, 0)), max(0, out)}
}

type Call struct {
	ID, Name, Args string
	Index          int
}
type answerPart struct {
	text string
	call *Call
}
type Answer struct {
	ID, Text, Stop string
	Calls          []Call
	Usage          Usage
	parts          []answerPart
	Err            error
}

func first(v any) O {
	a := ir.List(v)
	if len(a) == 0 {
		return nil
	}
	return ir.Obj(a[0])
}
func Decode(proto string, o O) Answer {
	a := Answer{ID: ir.Str(o["id"]), Usage: usage(o)}
	var text strings.Builder
	addText := func(s string) { text.WriteString(s); a.parts = append(a.parts, answerPart{text: s}) }
	addCall := func(id, name, args string) {
		c := Call{id, name, args, len(a.Calls)}
		a.Calls = append(a.Calls, c)
		a.parts = append(a.parts, answerPart{call: &c})
	}
	if o == nil || o["error"] != nil {
		a.Err = errors.New("invalid upstream response")
		return a
	}
	switch proto {
	case "chat":
		c := first(o["choices"])
		m := ir.Obj(c["message"])
		if m == nil {
			a.Err = errors.New("missing chat message")
			break
		}
		if s, ok := m["content"].(string); ok {
			addText(s)
		} else {
			for _, j := range ir.List(m["content"]) {
				part := ir.Obj(j)
				if part["type"] == "text" {
					addText(ir.Str(part["text"]))
				}
			}
		}
		if s := ir.Str(m["refusal"]); s != "" {
			addText(s)
		}
		a.Stop = ir.Str(c["finish_reason"])
		for _, j := range ir.List(m["tool_calls"]) {
			t := ir.Obj(j)
			f := ir.Obj(t["function"])
			addCall(ir.Str(t["id"]), ir.Str(f["name"]), ir.Str(f["arguments"]))
		}
	case "anthropic":
		if ir.List(o["content"]) == nil {
			a.Err = errors.New("missing message content")
			break
		}
		for _, j := range ir.List(o["content"]) {
			v := ir.Obj(j)
			switch ir.Str(v["type"]) {
			case "text":
				addText(ir.Str(v["text"]))
			case "tool_use":
				addCall(ir.Str(v["id"]), ir.Str(v["name"]), ir.JSON(v["input"]))
			}
		}
		a.Stop = ir.Str(o["stop_reason"])
	case "responses":
		if o["status"] == "failed" || ir.List(o["output"]) == nil {
			a.Err = errors.New("missing Responses output")
			break
		}
		if o["status"] == "incomplete" {
			a.Stop = ir.Str(ir.Obj(o["incomplete_details"])["reason"])
		}
		for _, j := range ir.List(o["output"]) {
			v := ir.Obj(j)
			switch ir.Str(v["type"]) {
			case "function_call":
				addCall(ir.Str(v["call_id"]), ir.Str(v["name"]), ir.Str(v["arguments"]))
			case "message":
				for _, item := range ir.List(v["content"]) {
					p := ir.Obj(item)
					switch ir.Str(p["type"]) {
					case "output_text":
						addText(ir.Str(p["text"]))
					case "refusal":
						addText(ir.Str(p["refusal"]))
					}
				}
			}
		}
	case "gemini":
		a.ID = ir.Str(o["responseId"])
		c := first(o["candidates"])
		if c == nil {
			a.Err = errors.New("no Gemini completion candidate")
			break
		}
		for _, j := range ir.List(ir.Obj(c["content"])["parts"]) {
			v := ir.Obj(j)
			if thought, _ := v["thought"].(bool); thought {
				continue
			}
			if s, ok := v["text"].(string); ok {
				addText(s)
			}
			if f := ir.Obj(v["functionCall"]); f != nil {
				args := f["args"]
				if args == nil {
					args = O{}
				}
				addCall(ir.Str(f["id"]), ir.Str(f["name"]), ir.JSON(args))
			}
		}
		a.Stop = ir.Str(c["finishReason"])
	default:
		a.Err = errors.New("unknown response protocol")
	}
	a.Text = text.String()
	return a
}
func stopKind(s string, tools bool) string {
	switch strings.ToLower(s) {
	case "length", "max_tokens", "max_output_tokens", "model_context_window_exceeded":
		return "length"
	case "content_filter", "refusal", "safety", "recitation", "blocklist", "prohibited_content", "spii":
		return "content_filter"
	}
	if tools {
		return "tool_calls"
	}
	return "stop"
}
func StopReason(s string) string { return stopKind(s, false) }
func anthropicStop(reason string) string {
	return map[string]string{"stop": "end_turn", "tool_calls": "tool_use", "length": "max_tokens", "content_filter": "refusal"}[reason]
}
func geminiStop(reason string) string {
	return map[string]string{"stop": "STOP", "tool_calls": "STOP", "length": "MAX_TOKENS", "content_filter": "SAFETY"}[reason]
}
func responsesStop(reason string) string {
	if reason == "length" {
		return "max_output_tokens"
	}
	return "content_filter"
}
func geminiUsage(u Usage) O {
	return O{"promptTokenCount": u.Input, "cachedContentTokenCount": u.Cache, "candidatesTokenCount": u.Output, "totalTokenCount": u.Input + u.Output}
}
func (a Answer) RenderChecked(p, model string) (O, error) {
	if a.Err != nil {
		return nil, a.Err
	}
	id := a.ID
	if id == "" {
		id = "hr_" + config.Random()[:24]
	}
	parts := a.parts
	if parts == nil {
		if a.Text != "" || len(a.Calls) == 0 {
			parts = append(parts, answerPart{text: a.Text})
		}
		for i := range a.Calls {
			parts = append(parts, answerPart{call: &a.Calls[i]})
		}
	}
	blocks := []any{}
	var calls []any
	for i, part := range parts {
		if part.call == nil {
			switch p {
			case "gemini":
				blocks = append(blocks, O{"text": part.text})
			case "responses":
				blocks = append(blocks, O{"type": "message", "id": "msg_" + id + "_" + strconv.Itoa(i), "status": "completed", "role": "assistant", "content": []any{O{"type": "output_text", "text": part.text, "annotations": []any{}, "logprobs": []any{}}}})
			default:
				blocks = append(blocks, O{"type": "text", "text": part.text})
			}
			continue
		}
		c := *part.call
		if c.Name == "" {
			return nil, errors.New("function call missing name")
		}
		if c.ID == "" {
			c.ID = "call_" + id + "_" + strconv.Itoa(i)
		}
		var args O
		if c.Args == "" {
			c.Args = "{}"
		}
		if e := json.Unmarshal([]byte(c.Args), &args); e != nil || args == nil {
			return nil, errors.New("function arguments must be a JSON object")
		}
		switch p {
		case "chat":
			calls = append(calls, O{"id": c.ID, "type": "function", "function": O{"name": c.Name, "arguments": c.Args}})
		case "anthropic":
			blocks = append(blocks, O{"type": "tool_use", "id": c.ID, "name": c.Name, "input": args})
		case "gemini":
			blocks = append(blocks, O{"functionCall": O{"id": c.ID, "name": c.Name, "args": args}})
		case "responses":
			blocks = append(blocks, O{"type": "function_call", "id": "fc_" + id + "_" + strconv.Itoa(i), "call_id": c.ID, "name": c.Name, "arguments": c.Args, "status": "completed"})
		}
	}
	u := a.Usage
	reason := stopKind(a.Stop, len(a.Calls) > 0)
	switch p {
	case "chat":
		m := O{"role": "assistant", "content": a.Text}
		if len(calls) > 0 {
			m["tool_calls"] = calls
		}
		return O{"id": id, "created": time.Now().Unix(), "object": "chat.completion", "model": model, "choices": []any{O{"index": 0, "message": m, "finish_reason": reason}}, "usage": O{"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Input + u.Output, "prompt_tokens_details": O{"cached_tokens": u.Cache}}}, nil
	case "anthropic":
		return O{"id": id, "type": "message", "role": "assistant", "model": model, "content": blocks, "stop_reason": anthropicStop(reason), "stop_sequence": nil, "usage": O{"input_tokens": max(0, u.Input-u.Cache), "cache_read_input_tokens": u.Cache, "output_tokens": u.Output}}, nil
	case "gemini":
		return O{"responseId": id, "modelVersion": model, "candidates": []any{O{"index": 0, "content": O{"role": "model", "parts": blocks}, "finishReason": geminiStop(reason)}}, "usageMetadata": geminiUsage(u)}, nil
	case "responses":
		s := streamState{id: id, model: model, usage: u, created: time.Now().Unix()}
		status := "completed"
		if reason == "length" || reason == "content_filter" {
			status = "incomplete"
		}
		out := s.responseObject(status, blocks)
		if status == "incomplete" {
			out["incomplete_details"] = O{"reason": responsesStop(reason)}
		}
		return out, nil
	default:
		return nil, errors.New("unknown response protocol")
	}
}
func (a Answer) Render(p, model string) O { v, _ := a.RenderChecked(p, model); return v }
