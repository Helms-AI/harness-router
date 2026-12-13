package egress

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
)

var buffers = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

const maxFrame = 2 << 20
const maxParts = 256
const maxToolArgs = 2 << 20

type partKey struct {
	tool           bool
	index, content int
}
type streamPart struct {
	wrote                bool
	key                  partKey
	slot, toolIndex      int
	itemID, callID, name string
	closed               bool
	history              replay
	arguments            strings.Builder
}
type streamState struct {
	firstContent                      func()
	replayBytes                       int64
	completed                         O
	id, model, source, target, stop   string
	usage                             Usage
	started, terminal                 bool
	seq, nTools, argBytes, geminiCall int
	parts                             map[partKey]*streamPart
	order                             []*streamPart
	w                                 *bufio.Writer
	created                           int64
}

func (s *streamState) emit(event string, v O, large bool) error {
	if event != "" {
		if _, e := fmt.Fprintf(s.w, "event: %s\n", event); e != nil {
			return e
		}
	}
	if _, e := s.w.WriteString("data: "); e != nil {
		return e
	}
	if large {
		if e := writeJSON(s.w, v); e != nil {
			return e
		}
	} else {
		b, e := json.Marshal(v)
		if e != nil {
			return e
		}
		if _, e = s.w.Write(b); e != nil {
			return e
		}
	}
	_, e := s.w.WriteString("\n\n")
	return e
}
func (s *streamState) named(event string, v O, large bool) error {
	v["type"] = event
	if s.target == "responses" {
		v["sequence_number"] = s.seq
		s.seq++
	}
	return s.emit(event, v, large)
}
func (s *streamState) responseObject(status string, out []any) O {
	u := s.usage
	return O{"object": "response", "id": s.id, "model": s.model, "created_at": s.created, "status": status, "error": nil, "incomplete_details": nil, "output": out, "parallel_tool_calls": true, "usage": O{"input_tokens": u.Input, "input_tokens_details": O{"cached_tokens": u.Cache}, "output_tokens": u.Output, "output_tokens_details": O{"reasoning_tokens": 0}, "total_tokens": u.Input + u.Output}}
}
func (s *streamState) chat(delta O, finish any, usage bool) error {
	o := O{"object": "chat.completion.chunk", "id": s.id, "created": s.created, "model": s.model, "choices": []any{O{"index": 0, "delta": delta, "finish_reason": finish}}}
	if usage {
		u := s.usage
		o["choices"] = []any{}
		o["usage"] = O{"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Input + u.Output, "prompt_tokens_details": O{"cached_tokens": u.Cache}}
	}
	return s.emit("", o, false)
}
func (s *streamState) start() error {
	if s.started {
		return nil
	}
	s.started = true
	switch s.target {
	case "chat":
		return s.chat(O{"role": "assistant", "content": ""}, nil, false)
	case "anthropic":
		return s.named("message_start", O{"message": O{"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": O{"input_tokens": max(0, s.usage.Input-s.usage.Cache), "cache_read_input_tokens": s.usage.Cache, "output_tokens": 0}}}, false)
	case "responses":
		for _, e := range []string{"response.created", "response.in_progress"} {
			if err := s.named(e, O{"response": s.responseObject("in_progress", []any{})}, false); err != nil {
				return err
			}
		}
	}
	return nil
}
func (p *streamPart) item(done bool) O {
	status := "in_progress"
	var value any = ""
	if done {
		status = "completed"
		value = &p.history
	}
	if p.key.tool {
		return O{"id": p.itemID, "type": "function_call", "name": p.name, "call_id": p.callID, "arguments": value, "status": status}
	}
	content := []any{}
	if done {
		content = []any{O{"type": "output_text", "text": value, "annotations": []any{}, "logprobs": []any{}}}
	}
	return O{"id": p.itemID, "type": "message", "role": "assistant", "content": content, "status": status}
}
func (s *streamState) part(key partKey, id, name string) (*streamPart, error) {
	if p := s.parts[key]; p != nil {
		if p.closed {
			return nil, errors.New("upstream sent content after item completion")
		}
		return p, nil
	}
	if len(s.order) >= maxParts {
		return nil, errors.New("too many output parts")
	}
	if e := s.start(); e != nil {
		return nil, e
	}
	slot := len(s.order)
	p := &streamPart{key: key, slot: slot, itemID: "msg_" + s.id + "_" + strconv.Itoa(slot), name: name}
	if key.tool {
		if name == "" {
			return nil, errors.New("upstream function call missing name")
		}
		p.callID = id
		if p.callID == "" {
			p.callID = "call_" + s.id + "_" + strconv.Itoa(slot)
		}
		p.itemID = "fc_" + s.id + "_" + strconv.Itoa(slot)
		p.toolIndex = s.nTools
		s.nTools++
	}
	s.order = append(s.order, p)
	s.parts[key] = p
	var e error
	switch s.target {
	case "anthropic":
		block := O{"type": "text", "text": ""}
		if key.tool {
			block = O{"type": "tool_use", "name": p.name, "id": p.callID, "input": O{}}
		}
		e = s.named("content_block_start", O{"index": slot, "content_block": block}, false)
	case "responses":
		e = s.named("response.output_item.added", O{"output_index": slot, "item": p.item(false)}, false)
		if e == nil && !key.tool {
			e = s.named("response.content_part.added", O{"output_index": slot, "content_index": 0, "item_id": p.itemID, "part": O{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}}}, false)
		}
	case "chat":
		if key.tool {
			e = s.chat(O{"tool_calls": []any{O{"index": p.toolIndex, "id": p.callID, "type": "function", "function": O{"name": p.name, "arguments": ""}}}}, nil, false)
		}
	}
	return p, e
}
func (s *streamState) delta(key partKey, id, name, text string) error {
	if s.firstContent != nil && (text != "" || (key.tool && name != "")) {
		s.firstContent()
		s.firstContent = nil
	}
	p, e := s.part(key, id, name)
	if e != nil {
		return e
	}
	if text == "" {
		return nil
	}
	p.wrote = true
	switch s.target {
	case "responses":
		before := p.history.size
		if int64(len(text)) > maxReplayBytes-s.replayBytes {
			return errors.New("response replay exceeds limit")
		}
		if e = p.history.append(text); e != nil {
			return e
		}
		s.replayBytes += p.history.size - before
		if s.replayBytes > maxReplayBytes {
			return errors.New("response replay exceeds limit")
		}
		typ := "response.output_text.delta"
		v := O{"item_id": p.itemID, "output_index": p.slot, "delta": text}
		if key.tool {
			typ = "response.function_call_arguments.delta"
		} else {
			v["content_index"] = 0
			v["logprobs"] = []any{}
		}
		return s.named(typ, v, false)
	case "anthropic":
		delta := O{"type": "text_delta", "text": text}
		if key.tool {
			delta = O{"type": "input_json_delta", "partial_json": text}
		}
		return s.named("content_block_delta", O{"index": p.slot, "delta": delta}, false)
	case "chat":
		delta := O{"content": text}
		if key.tool {
			delta = O{"tool_calls": []any{O{"index": p.toolIndex, "function": O{"arguments": text}}}}
		}
		return s.chat(delta, nil, false)
	case "gemini":
		if key.tool {
			if len(text) > maxToolArgs-s.argBytes {
				return errors.New("streamed tool arguments exceed limit")
			}
			s.argBytes += len(text)
			p.arguments.WriteString(text)
			return nil
		}
		return s.gemini(O{"text": text})
	}
	return nil
}
func (s *streamState) gemini(part O) error {
	return s.emit("", O{"responseId": s.id, "modelVersion": s.model, "candidates": []any{O{"index": 0, "content": O{"role": "model", "parts": []any{part}}}}}, false)
}
func (s *streamState) closePart(p *streamPart) error {
	if p == nil || p.closed {
		return nil
	}
	p.closed = true
	switch s.target {
	case "anthropic":
		return s.named("content_block_stop", O{"index": p.slot}, false)
	case "gemini":
		if p.key.tool {
			var args O
			if p.arguments.Len() == 0 {
				args = O{}
			} else if e := json.Unmarshal([]byte(p.arguments.String()), &args); e != nil || args == nil {
				return errors.New("invalid function arguments")
			}
			s.argBytes -= p.arguments.Len()
			p.arguments.Reset()
			return s.gemini(O{"functionCall": O{"id": p.callID, "name": p.name, "args": args}})
		}
	case "responses":
		if p.key.tool {
			if e := s.named("response.function_call_arguments.done", O{"item_id": p.itemID, "output_index": p.slot, "name": p.name, "arguments": &p.history}, true); e != nil {
				return e
			}
		} else {
			if e := s.named("response.output_text.done", O{"item_id": p.itemID, "output_index": p.slot, "content_index": 0, "text": &p.history, "logprobs": []any{}}, true); e != nil {
				return e
			}
			if e := s.named("response.content_part.done", O{"item_id": p.itemID, "output_index": p.slot, "content_index": 0, "part": O{"type": "output_text", "text": &p.history, "annotations": []any{}, "logprobs": []any{}}}, true); e != nil {
				return e
			}
		}
		return s.named("response.output_item.done", O{"output_index": p.slot, "item": p.item(true)}, true)
	}
	return nil
}
func (s *streamState) finishResponseItem(index int, item O) error {
	emitIfMissing := func(key partKey, id, name, value string) error {
		if p := s.parts[key]; p != nil && (p.closed || p.wrote) {
			return nil
		}
		return s.delta(key, id, name, value)
	}
	switch ir.Str(item["type"]) {
	case "function_call":
		return emitIfMissing(partKey{tool: true, index: index}, ir.Str(item["call_id"]), ir.Str(item["name"]), ir.Str(item["arguments"]))
	case "message":
		for j, raw := range ir.List(item["content"]) {
			p := ir.Obj(raw)
			key := partKey{index: index, content: j}
			switch ir.Str(p["type"]) {
			case "output_text":
				if e := emitIfMissing(key, "", "", ir.Str(p["text"])); e != nil {
					return e
				}
			case "refusal":
				if e := emitIfMissing(key, "", "", ir.Str(p["refusal"])); e != nil {
					return e
				}
			}
		}
	}
	return nil
}
func (s *streamState) consume(o O) error {
	s.usage.Merge(usage(o))
	kind := ir.Str(o["type"])
	if o["error"] != nil || kind == "error" || kind == "response.failed" {
		return errors.New("upstream stream failed")
	}
	switch s.source {
	case "chat":
		for _, v := range ir.List(o["choices"]) {
			choice := ir.Obj(v)
			if ir.Num(choice["index"]) != 0 {
				continue
			}
			d := ir.Obj(choice["delta"])
			if d["role"] != nil {
				if e := s.start(); e != nil {
					return e
				}
			}
			if text := ir.Str(d["content"]); text != "" {
				if e := s.delta(partKey{}, "", "", text); e != nil {
					return e
				}
			}
			for _, j := range ir.List(d["tool_calls"]) {
				t := ir.Obj(j)
				f := ir.Obj(t["function"])
				if e := s.delta(partKey{tool: true, index: ir.Num(t["index"])}, ir.Str(t["id"]), ir.Str(f["name"]), ir.Str(f["arguments"])); e != nil {
					return e
				}
			}
			if finish := ir.Str(choice["finish_reason"]); finish != "" {
				s.stop = finish
			}
		}
	case "anthropic":
		i := ir.Num(o["index"])
		switch kind {
		case "message_start":
			s.usage.Merge(usage(ir.Obj(o["message"])))
			return s.start()
		case "content_block_start":
			b := ir.Obj(o["content_block"])
			switch ir.Str(b["type"]) {
			case "text":
				return s.delta(partKey{index: i}, "", "", ir.Str(b["text"]))
			case "tool_use":
				args := ""
				if v := ir.Obj(b["input"]); len(v) > 0 {
					args = ir.JSON(v)
				}
				return s.delta(partKey{tool: true, index: i}, ir.Str(b["id"]), ir.Str(b["name"]), args)
			}
		case "content_block_delta":
			d := ir.Obj(o["delta"])
			switch ir.Str(d["type"]) {
			case "input_json_delta":
				return s.delta(partKey{tool: true, index: i}, "", "", ir.Str(d["partial_json"]))
			case "text_delta":
				return s.delta(partKey{index: i}, "", "", ir.Str(d["text"]))
			}
		case "content_block_stop":
			for _, k := range []partKey{{index: i}, {tool: true, index: i}} {
				if e := s.closePart(s.parts[k]); e != nil {
					return e
				}
			}
		case "message_delta":
			s.stop = ir.Str(ir.Obj(o["delta"])["stop_reason"])
		case "message_stop":
			s.terminal = true
		}
	case "responses":
		i := ir.Num(o["output_index"])
		j := ir.Num(o["content_index"])
		text := partKey{index: i, content: j}
		tool := partKey{tool: true, index: i}
		switch kind {
		case "response.created":
			return s.start()
		case "response.output_item.added":
			v := ir.Obj(o["item"])
			if v["type"] == "function_call" {
				return s.delta(tool, ir.Str(v["call_id"]), ir.Str(v["name"]), ir.Str(v["arguments"]))
			}
		case "response.output_text.delta", "response.refusal.delta":
			return s.delta(text, "", "", ir.Str(o["delta"]))
		case "response.function_call_arguments.delta":
			return s.delta(tool, "", "", ir.Str(o["delta"]))
		case "response.output_text.done":
			if s.parts[text] == nil && ir.Str(o["text"]) != "" {
				if e := s.delta(text, "", "", ir.Str(o["text"])); e != nil {
					return e
				}
			}
		case "response.output_item.done":
			if e := s.finishResponseItem(i, ir.Obj(o["item"])); e != nil {
				return e
			}
			for _, p := range s.order {
				if p.key.index == i {
					if e := s.closePart(p); e != nil {
						return e
					}
				}
			}
		case "response.completed", "response.incomplete":
			s.terminal = true
			v := ir.Obj(o["response"])
			s.usage.Merge(usage(v))
			for index, raw := range ir.List(v["output"]) {
				if e := s.finishResponseItem(index, ir.Obj(raw)); e != nil {
					return e
				}
			}
			if kind == "response.incomplete" {
				s.stop = ir.Str(ir.Obj(v["incomplete_details"])["reason"])
			}
		}
	case "gemini":
		cand := first(o["candidates"])
		for _, raw := range ir.List(ir.Obj(cand["content"])["parts"]) {
			p := ir.Obj(raw)
			if t, _ := p["thought"].(bool); t {
				continue
			}
			if text := ir.Str(p["text"]); text != "" {
				if e := s.delta(partKey{}, "", "", text); e != nil {
					return e
				}
			}
			if f := ir.Obj(p["functionCall"]); f != nil {
				k := partKey{tool: true, index: s.geminiCall}
				s.geminiCall++
				a := f["args"]
				if a == nil {
					a = O{}
				}
				if e := s.delta(k, ir.Str(f["id"]), ir.Str(f["name"]), ir.JSON(a)); e != nil {
					return e
				}
				if e := s.closePart(s.parts[k]); e != nil {
					return e
				}
			}
		}
		if reason := ir.Str(cand["finishReason"]); reason != "" {
			s.stop = reason
			s.terminal = true
		}
	}
	return nil
}
func (s *streamState) end() error {
	if !s.terminal {
		return io.ErrUnexpectedEOF
	}
	if e := s.start(); e != nil {
		return e
	}
	for _, p := range s.order {
		if e := s.closePart(p); e != nil {
			return e
		}
	}
	reason := stopKind(s.stop, s.nTools > 0)
	u := s.usage
	switch s.target {
	case "chat":
		if e := s.chat(O{}, reason, false); e != nil {
			return e
		}
		if u.Input != 0 || u.Output != 0 {
			if e := s.chat(nil, nil, true); e != nil {
				return e
			}
		}
		_, e := s.w.WriteString("data: [DONE]\n\n")
		return e
	case "anthropic":
		if e := s.named("message_delta", O{"delta": O{"stop_reason": anthropicStop(reason), "stop_sequence": nil}, "usage": O{"input_tokens": max(0, u.Input-u.Cache), "cache_read_input_tokens": u.Cache, "output_tokens": u.Output}}, false); e != nil {
			return e
		}
		return s.named("message_stop", O{}, false)
	case "gemini":
		return s.emit("", O{"responseId": s.id, "modelVersion": s.model, "candidates": []any{O{"index": 0, "finishReason": geminiStop(reason)}}, "usageMetadata": geminiUsage(u)}, false)
	case "responses":
		output := make([]any, 0, len(s.order))
		for _, p := range s.order {
			output = append(output, p.item(true))
		}
		status := "completed"
		if reason == "length" || reason == "content_filter" {
			status = "incomplete"
		}
		resp := s.responseObject(status, output)
		if status == "incomplete" {
			resp["incomplete_details"] = O{"reason": responsesStop(reason)}
		}
		s.completed = resp
		return s.named("response."+status, O{"response": resp}, true)
	}
	return nil
}
func (s *streamState) failure() {
	msg := "Upstream stream ended before completion"
	switch s.target {
	case "responses":
		resp := s.responseObject("failed", []any{})
		resp["error"] = O{"code": "server_error", "message": msg}
		_ = s.named("response.failed", O{"response": resp}, false)
	case "anthropic":
		_ = s.named("error", O{"error": O{"type": "api_error", "message": msg}}, false)
	default:
		_ = s.emit("", O{"error": O{"message": msg, "type": "upstream_error"}}, false)
	}
}

// Relay preserves native frames and translates one bounded SSE event at a time.
func Relay(w http.ResponseWriter, src io.Reader, source, target, model string) (Usage, string, error) {
	return RelayWithResponse(w, src, source, target, model, nil)
}

// RelayWithResponse hands an optional caller the terminal Responses document.
// The callback must consume write before returning; the encrypted replay is
// destroyed when the relay exits, also on cancellation and error.
func RelayWithResponse(w http.ResponseWriter, src io.Reader, source, target, model string, save func(string, func(io.Writer) error)) (Usage, string, error) {
	return RelayObserved(w, src, source, target, model, save, nil)
}

// RelayObserved fires firstContent exactly once for visible generated content.
func RelayObserved(w http.ResponseWriter, src io.Reader, source, target, model string, save func(string, func(io.Writer) error), firstContent func()) (Usage, string, error) {
	if source == target {
		return relayNative(w, src, source, save, firstContent)
	}
	s := streamState{firstContent: firstContent, id: "hr_" + config.Random()[:24], created: time.Now().Unix(), source: source, target: target, model: model, parts: map[partKey]*streamPart{}, w: bufio.NewWriterSize(w, 8192)}
	defer func() {
		for _, p := range s.order {
			p.history.close()
		}
	}()
	flush := func() error {
		if e := s.w.Flush(); e != nil {
			return e
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return nil
	}
	err := s.readFrames(src, flush)
	if err == nil {
		err = s.end()
	}
	if err != nil {
		s.failure()
	}
	if e := flush(); err == nil {
		err = e
	}
	if err == nil && s.completed != nil && save != nil {
		save(s.id, func(w io.Writer) error { return writeJSON(w, s.completed) })
	}
	return s.usage, s.id, err
}
