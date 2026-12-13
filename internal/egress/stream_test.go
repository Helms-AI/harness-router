package egress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/ir"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

const sampleText = "A quote \"hi\".\nSnow ☃."
const sampleArgs = "{\"x\":\"☃\"}"

func fixtures() map[string]string {
	frame := func(v O) string { b, _ := json.Marshal(v); return "data: " + string(b) + "\n\n" }
	named := func(typ string, v O) string { v["type"] = typ; return "event: " + typ + "\n" + frame(v) }
	chat := func(d O, stop any) string {
		return frame(O{"id": "chat-1", "choices": []any{O{"index": 0, "delta": d, "finish_reason": stop}}})
	}
	fn := func(id, name, args string) O {
		return O{"tool_calls": []any{O{"index": 0, "id": id, "function": O{"name": name, "arguments": args}}}}
	}
	c := chat(O{"role": "assistant"}, nil) + chat(O{"content": sampleText}, nil) + chat(fn("call-1", "weather", "{\"x\":"), nil) + chat(fn("", "", "\"☃\"}"), nil) + chat(O{}, "tool_calls") + frame(O{"choices": []any{}, "usage": O{"prompt_tokens": 7, "completion_tokens": 9, "prompt_tokens_details": O{"cached_tokens": 2}}}) + "data: [DONE]\n\n"
	a := named("message_start", O{"message": O{"id": "msg1", "usage": O{"input_tokens": 5, "cache_read_input_tokens": 2, "output_tokens": 1}}}) + named("content_block_start", O{"index": 0, "content_block": O{"type": "text", "text": ""}}) + named("content_block_delta", O{"index": 0, "delta": O{"type": "text_delta", "text": sampleText}}) + named("content_block_stop", O{"index": 0}) + named("content_block_start", O{"index": 1, "content_block": O{"type": "tool_use", "id": "call-1", "name": "weather", "input": O{}}}) + named("content_block_delta", O{"index": 1, "delta": O{"type": "input_json_delta", "partial_json": sampleArgs}}) + named("content_block_stop", O{"index": 1}) + named("message_delta", O{"delta": O{"stop_reason": "tool_use"}, "usage": O{"output_tokens": 9}}) + named("message_stop", O{})
	textItem := O{"id": "m1", "type": "message", "role": "assistant", "content": []any{O{"type": "output_text", "text": sampleText}}}
	toolItem := O{"id": "fc1", "call_id": "call-1", "type": "function_call", "name": "weather", "arguments": sampleArgs}
	r := named("response.created", O{"response": O{"id": "r1", "output": []any{}}}) + named("response.output_text.delta", O{"item_id": "m1", "output_index": 0, "content_index": 0, "delta": sampleText}) + named("response.output_item.done", O{"output_index": 0, "item": textItem}) + named("response.output_item.added", O{"output_index": 1, "item": O{"id": "fc1", "type": "function_call", "call_id": "call-1", "name": "weather", "arguments": ""}}) + named("response.function_call_arguments.delta", O{"output_index": 1, "item_id": "fc1", "delta": sampleArgs}) + named("response.output_item.done", O{"output_index": 1, "item": toolItem}) + named("response.completed", O{"response": O{"id": "r1", "output": []any{textItem, toolItem}, "usage": O{"input_tokens": 7, "output_tokens": 9, "input_tokens_details": O{"cached_tokens": 2}}}})
	g := frame(O{"responseId": "g1", "candidates": []any{O{"content": O{"role": "model", "parts": []any{O{"thought": true, "text": "secret reasoning"}, O{"text": sampleText}}}}}}) + frame(O{"responseId": "g1", "candidates": []any{O{"content": O{"role": "model", "parts": []any{O{"functionCall": O{"name": "weather", "id": "call-1", "args": O{"x": "☃"}}}}}, "finishReason": "STOP"}}, "usageMetadata": O{"promptTokenCount": 7, "cachedContentTokenCount": 2, "candidatesTokenCount": 9}})
	return map[string]string{"chat": c, "anthropic": a, "responses": r, "gemini": g}
}
func objects(raw string) []O {
	var out []O
	for _, l := range strings.Split(raw, "\n") {
		v := strings.TrimSpace(strings.TrimPrefix(l, "data: "))
		if !strings.HasPrefix(l, "data: ") || v == "[DONE]" {
			continue
		}
		var o O
		if json.Unmarshal([]byte(v), &o) == nil {
			out = append(out, o)
		}
	}
	return out
}
func TestRelayAllProtocols(t *testing.T) {
	fs := fixtures()
	for source, wire := range fs {
		for target := range fs {
			t.Run(source+"-"+target, func(t *testing.T) {
				dst := httptest.NewRecorder()
				idSaved := ""
				var captured O
				usage, id, e := RelayWithResponse(dst, strings.NewReader(wire), source, target, "model", func(id string, write func(io.Writer) error) {
					idSaved = id
					var b bytes.Buffer
					if e := write(&b); e != nil {
						t.Fatal(e)
					}
					if e := json.Unmarshal(b.Bytes(), &captured); e != nil {
						t.Fatal(e)
					}
				})
				if e != nil {
					t.Fatal(e)
				}
				if id == "" || usage != (Usage{7, 2, 9}) {
					t.Fatalf("metadata %q %#v", id, usage)
				}
				if source == target {
					if dst.Body.String() != wire {
						t.Fatal("native bytes changed")
					}
					if target != "responses" {
						return
					}
				}
				got := dst.Body.String()
				if strings.Contains(got, "secret reasoning") {
					t.Fatal("leaked signed/private thought")
				}
				switch target {
				case "responses":
					if idSaved != id {
						t.Fatal("response capture ID mismatch")
					}
					out := ir.List(captured["output"])
					if len(out) != 2 {
						t.Fatal(captured)
					}
					text := ir.Str(first(ir.Obj(out[0])["content"])["text"])
					fn := ir.Obj(out[1])
					if text != sampleText || fn["name"] != "weather" || fn["arguments"] != sampleArgs {
						t.Fatal(captured)
					}
					if source != "responses" {
						kinds := map[string]int{}
						for _, o := range objects(got) {
							kinds[ir.Str(o["type"])]++
						}
						for _, k := range []string{"response.output_text.done", "response.content_part.done", "response.function_call_arguments.done", "response.completed"} {
							if kinds[k] != 1 {
								t.Fatalf("missing/duplicate %s: %v", k, kinds)
							}
						}
						if kinds["response.output_item.done"] != 2 {
							t.Fatal(kinds)
						}
					}
				case "anthropic":
					seen := map[int]string{}
					closed := map[int]bool{}
					var text, args string
					for _, o := range objects(got) {
						i := ir.Num(o["index"])
						switch o["type"] {
						case "content_block_start":
							if _, ok := seen[i]; ok {
								t.Fatal("index reused")
							}
							seen[i] = ir.Str(ir.Obj(o["content_block"])["type"])
						case "content_block_delta":
							if closed[i] || seen[i] == "" {
								t.Fatal("delta outside block")
							}
							d := ir.Obj(o["delta"])
							text += ir.Str(d["text"])
							args += ir.Str(d["partial_json"])
						case "content_block_stop":
							closed[i] = true
						}
					}
					if len(closed) != 2 || text != sampleText || args != sampleArgs || !strings.Contains(got, "message_stop") {
						t.Fatalf("text %s, args %s", text, args)
					}
				case "chat":
					var text, args, name string
					for _, o := range objects(got) {
						d := ir.Obj(first(o["choices"])["delta"])
						text += ir.Str(d["content"])
						f := ir.Obj(first(d["tool_calls"])["function"])
						name += ir.Str(f["name"])
						args += ir.Str(f["arguments"])
					}
					if text != sampleText || args != sampleArgs || name != "weather" || !strings.HasSuffix(got, "data: [DONE]\n\n") {
						t.Fatal(got)
					}
				case "gemini":
					var text, args string
					for _, o := range objects(got) {
						a := Decode("gemini", o)
						text += a.Text
						for _, c := range a.Calls {
							args += c.Args
						}
					}
					if text != sampleText || args != sampleArgs || !strings.Contains(got, "finishReason") {
						t.Fatal(got)
					}
				}
			})
		}
	}
}
func TestRelayRejectsTruncatedStreams(t *testing.T) {
	for src, chunk := range map[string]string{
		"chat":      `{"choices":[{"delta":{"content":"partial"}}]}`,
		"responses": `{"type":"response.output_text.delta","delta":"partial","output_index":0}`,
		"anthropic": `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"partial"}}`,
		"gemini":    `{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`,
	} {
		for _, target := range []string{src, "responses", "anthropic"} {
			t.Run(src+"-"+target, func(t *testing.T) {
				raw := "data: " + chunk + "\n\n"
				w := httptest.NewRecorder()
				_, _, e := Relay(w, strings.NewReader(raw), src, target, "model")
				if !errors.Is(e, io.ErrUnexpectedEOF) {
					t.Fatal(e)
				}
				s := w.Body.String()
				if target == src {
					if s != raw {
						t.Fatal("rewritten native interruption")
					}
				} else if strings.Contains(s, "response.completed") || strings.Contains(s, "message_stop") || !strings.Contains(s, "partial") {
					t.Fatal(s)
				}
			})
		}
	}
}
func TestResponsesReplayLargeEscapedNative(t *testing.T) {
	p := strings.Repeat("abcd\\\"\n", 100000)
	response := O{"id": "big", "output": []any{O{"content": []any{O{"type": "output_text", "text": p}}}}}
	b, _ := json.Marshal(O{"type": "response.completed", "response": response})
	raw := "event: response.completed\ndata: " + string(b) + "\n\n"
	var saved bytes.Buffer
	_, _, e := RelayWithResponse(httptest.NewRecorder(), strings.NewReader(raw), "responses", "responses", "model", func(id string, write func(io.Writer) error) {
		if id != "big" {
			t.Fatalf("id %q", id)
		}
		if e := write(&saved); e != nil {
			t.Fatal(e)
		}
	})
	if e != nil {
		t.Fatal(e)
	}
	var o O
	if e = json.Unmarshal(saved.Bytes(), &o); e != nil {
		t.Fatal(e)
	}
	if s := ir.Str(first(first(o["output"])["content"])["text"]); s != p {
		t.Fatal("lost native output")
	}
}
func TestResultRoundTrip(t *testing.T) {
	a := Answer{Text: sampleText, Calls: []Call{{"call-1", "weather", sampleArgs, 0}}, Usage: Usage{7, 2, 9}}
	for _, p := range []string{"chat", "anthropic", "responses", "gemini"} {
		out, e := a.RenderChecked(p, "m")
		if e != nil {
			t.Fatal(e)
		}
		b, _ := json.Marshal(out)
		var wire O
		json.Unmarshal(b, &wire)
		for _, target := range []string{"chat", "anthropic", "responses", "gemini"} {
			got := Decode(p, wire)
			o, e := got.RenderChecked(target, "m")
			if e != nil {
				t.Fatal(e)
			}
			b, _ = json.Marshal(o)
			var v O
			json.Unmarshal(b, &v)
			again := Decode(target, v)
			if again.Text != sampleText || len(again.Calls) != 1 || again.Calls[0].Name != "weather" || again.Usage != a.Usage {
				t.Fatal(p, target, fmt.Sprint(again))
			}
		}
	}
	if _, e := Decode("responses", nil).RenderChecked("chat", "m"); e == nil {
		t.Fatal("accepted null response")
	}
	if _, e := (Answer{Calls: []Call{{"id", "tool", "[1", 0}}}).RenderChecked("anthropic", "m"); e == nil {
		t.Fatal("accepted broken tool args")
	}
}

func TestOversizedResponsesTerminalAfterDeltas(t *testing.T) {
	text := strings.Repeat("streaming text <&>", 190000)
	var wire bytes.Buffer
	for start := 0; start < len(text); start += 8192 {
		end := min(len(text), start+8192)
		v, _ := json.Marshal(O{"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "delta": text[start:end]})
		fmt.Fprintf(&wire, "event: response.output_text.delta\ndata: %s\n\n", v)
	}
	repeated, _ := json.Marshal(O{"type": "response.completed", "response": O{"id": "id", "output": []any{O{"content": []any{O{"type": "output_text", "text": text}}}}, "usage": O{"input_tokens": 4, "output_tokens": 7}}})
	fmt.Fprintf(&wire, "event: response.completed\ndata: %s\n\n", repeated)
	mock := httptest.NewRecorder()
	u, _, e := Relay(mock, &wire, "responses", "chat", "test")
	if e != nil {
		t.Fatal(e)
	}
	if u.Input != 4 || u.Output != 7 {
		t.Fatal(u)
	}
	total := 0
	for _, o := range objects(mock.Body.String()) {
		total += len(ir.Str(ir.Obj(first(o["choices"])["delta"])["content"]))
	}
	if total != len(text) {
		t.Errorf("translated %d text bytes, expected %d", total, len(text))
	}
}
func TestInterleavedToolCallsHaveStableOutputIndices(t *testing.T) {
	chunk := func(delta O) string {
		return "data: " + ir.JSON(O{"choices": []any{O{"delta": delta, "index": 0}}}) + "\n\n"
	}
	call := func(index int, name, args string) O {
		return O{"tool_calls": []any{O{"index": index, "function": O{"name": name, "arguments": args}}}}
	}
	wire := chunk(call(0, "first", "{\"a\":")) + chunk(call(1, "second", "{\"b\":")) + chunk(O{"content": "between"}) + chunk(call(0, "", "1}")) + chunk(call(1, "", "2}")) + "data: [DONE]\n\n"
	w := httptest.NewRecorder()
	var resp O
	_, _, e := RelayWithResponse(w, strings.NewReader(wire), "chat", "responses", "m", func(_ string, write func(io.Writer) error) {
		var b bytes.Buffer
		if err := write(&b); err != nil {
			t.Fatal(err)
		}
		json.Unmarshal(b.Bytes(), &resp)
	})
	if e != nil {
		t.Fatal(e)
	}
	parts := ir.List(resp["output"])
	if len(parts) != 3 || ir.Obj(parts[0])["arguments"] != "{\"a\":1}" || ir.Obj(parts[1])["arguments"] != "{\"b\":2}" || ir.Obj(parts[2])["type"] != "message" {
		t.Fatal(resp)
	}
	for _, o := range objects(w.Body.String()) {
		if o["type"] == "response.function_call_arguments.delta" {
			p := ir.Obj(parts[ir.Num(o["output_index"])])
			if p["id"] != o["item_id"] {
				t.Fatal("delta pointed to wrong output")
			}
		}
	}
}

// Give Relay one SSE chunk at a time so an envelope flush cannot masquerade
// as the first generated token.
type phasedStream struct {
	phases  []string
	current int
}

func (r *phasedStream) Read(p []byte) (int, error) {
	if r.current == len(r.phases) {
		return 0, io.EOF
	}
	chunk := r.phases[r.current]
	if len(chunk) > len(p) {
		panic("oversized test chunk")
	}
	r.current++
	return copy(p, chunk), nil
}
func TestFirstContentSkipsPingsAndEnvelopes(t *testing.T) {
	for source, frames := range map[string][]string{
		"chat":      {`{"choices":[{"delta":{"role":"assistant"}}]}`, `{"choices":[{"delta":{"content":"hello"}}]}`, "[DONE]"},
		"anthropic": {`{"type":"message_start","message":{"id":"m","content":[]}}`, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c","name":"weather","input":{}}}`, `{"type":"message_stop"}`},
		"responses": {`{"type":"response.created","response":{"id":"r","output":[]}}`, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"hi"}`, `{"type":"response.completed","response":{"id":"r","output":[]}}`},
		"gemini":    {`{"candidates":[{"content":{"parts":[{"thought":true,"text":"internal"}]}}]}`, `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`, `{"candidates":[{"finishReason":"STOP"}]}`},
	} {
		for _, target := range []string{source, "responses"} {
			r := phasedStream{phases: []string{": ping\n\n"}}
			for _, f := range frames {
				r.phases = append(r.phases, "data: "+f+"\n\n")
			}
			calls := 0
			_, _, e := RelayObserved(httptest.NewRecorder(), &r, source, target, "model", nil, func() {
				calls++
				if r.current != 3 {
					t.Errorf("%s to %s: content callback fired in phase %d", source, target, r.current)
				}
			})
			if e != nil || calls != 1 {
				t.Errorf("%s to %s: count %d err %v", source, target, calls, e)
			}
		}
	}
}
