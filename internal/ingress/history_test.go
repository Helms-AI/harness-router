package ingress_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
)

func responseID(t *testing.T, b []byte, stream bool) string {
	t.Helper()
	var obj map[string]any
	if !stream {
		if e := json.Unmarshal(b, &obj); e != nil {
			t.Fatal(e)
		}
	} else {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"response.completed"`) {
				var ev struct {
					Response map[string]any `json:"response"`
				}
				if e := json.Unmarshal([]byte(line[6:]), &ev); e != nil {
					t.Fatal(e)
				}
				obj = ev.Response
				break
			}
		}
	}
	id, _ := obj["id"].(string)
	if id == "" {
		t.Fatalf("missing response ID: %s", b)
	}
	return id
}
func TestTranslatedResponsesFollowup(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			var calls atomic.Int32
			back := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				var q obj
				if e := json.NewDecoder(r.Body).Decode(&q); e != nil {
					t.Error(e)
				}
				switch calls.Add(1) {
				case 1:
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Original answer\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
						return
					}
				case 2:
					if q["previous_response_id"] != nil {
						t.Error("opaque ID sent to chat backend")
					}
					b, _ := json.Marshal(q["messages"])
					if !bytes.Contains(b, []byte("Original question")) || !bytes.Contains(b, []byte("Original answer")) || !bytes.Contains(b, []byte("Follow-up")) || bytes.Contains(b, []byte("one-turn-only")) {
						t.Errorf("wrong replayed context: %s", b)
					}
				default:
					t.Error("unexpected upstream call")
				}
				json.NewEncoder(w).Encode(obj{"id": "upstream-id", "choices": []any{obj{"message": obj{"role": "assistant", "content": "Original answer"}, "finish_reason": "stop"}}})
			})
			api, front := system(t, map[string]config.Model{"local/chat": backend(back.URL, "chat")}, "local/chat")
			t.Cleanup(api.Close)
			path := "/h/codex/v1/responses"
			code, _, first := call(t, front, path, obj{"input": "Original question", "instructions": "one-turn-only", "model": "coding", "stream": stream})
			if code != 200 {
				t.Fatalf("%d %s", code, first)
			}
			id := responseID(t, first, stream)
			for _, query := range []struct{ scope, id string }{{"/h/pi/v1/responses", id}, {path, "missing-id"}} {
				code, _, _ := call(t, front, query.scope, obj{"input": "unrecognized", "previous_response_id": query.id, "model": "auto"})
				if code != 400 {
					t.Errorf("lookup %s returned %d", query.scope, code)
				}
			}
			code, _, second := call(t, front, path, obj{"input": "Follow-up", "previous_response_id": id, "store": false, "model": "auto"})
			if code != 200 {
				t.Fatalf("%d %s", code, second)
			}
			code, _, _ = call(t, front, path, obj{"input": "third", "previous_response_id": responseID(t, second, false)})
			if code != 400 {
				t.Fatal("store:false response was replayable")
			}
			if calls.Load() != 2 {
				t.Fatal("invalid IDs reached upstream")
			}
		})
	}
}
func TestNativeResponseIDBoundToOriginAndPrivateState(t *testing.T) {
	var nativeHits, cloudHits atomic.Int32
	native := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if nativeHits.Add(1) == 2 {
			if !bytes.Contains(b, []byte(`"previous_response_id":"resp_native"`)) || bytes.Contains(b, []byte("seed-private")) || !bytes.Contains(b, []byte("next turn")) {
				t.Errorf("native request replayed incorrectly: %s", b)
			}
		}
		fmt.Fprint(w, `{"id":"resp_native","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
	})
	cloud := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		cloudHits.Add(1)
		http.Error(w, "unexpected cloud call", 500)
	})
	m := backend(cloud.URL, "chat")
	m.Local = false
	api, front := system(t, map[string]config.Model{"local/responses": backend(native.URL, "responses"), "cloud/chat": m}, "local/responses")
	t.Cleanup(api.Close)
	for i, q := range []obj{{"model": "auto", "input": "@local seed-private"}, {"model": "cloud/chat", "previous_response_id": "resp_native", "input": "next turn"}} {
		code, _, out := call(t, front, "/v1/responses", q)
		if code != 200 || responseID(t, out, false) != "resp_native" {
			t.Fatalf("turn %d: %d %s", i, code, out)
		}
	}
	if cloudHits.Load() != 0 || nativeHits.Load() != 2 {
		t.Fatal("private origin affinity lost")
	}
}
func TestResponsesHandoffReplaysWithoutSendingOpaqueID(t *testing.T) {
	m1 := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"opaque_origin","object":"response","status":"completed","output":[{"type":"function_call","id":"fc_123","call_id":"call_123","name":"sum","arguments":"{\"a\":2}"}]}`)
	})
	var second atomic.Int32
	m2 := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		b, _ := io.ReadAll(r.Body)
		for _, part := range []string{"pick a tool", "function_call", "call_123", "function_call_output", "answer42"} {
			if !bytes.Contains(b, []byte(part)) {
				t.Errorf("handoff lost %s: %s", part, b)
			}
		}
		if bytes.Contains(b, []byte("opaque_origin")) {
			t.Error("foreign provider received opaque ID")
		}
		fmt.Fprint(w, `{"id":"new_origin","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
	})
	api, front := system(t, map[string]config.Model{"one/responses": backend(m1.URL, "responses"), "two/responses": backend(m2.URL, "responses")}, "one/responses")
	t.Cleanup(api.Close)
	code, _, raw := call(t, front, "/v1/responses", obj{"model": "one/responses", "input": "pick a tool"})
	if code != 200 {
		t.Fatal(string(raw))
	}
	code, _, raw = call(t, front, "/v1/responses", obj{"model": "two/responses", "previous_response_id": responseID(t, raw, false), "input": []any{obj{"type": "function_call_output", "call_id": "call_123", "output": "answer42"}}})
	if code != 200 || second.Load() != 1 {
		t.Fatalf("%d: %s", code, raw)
	}
}
