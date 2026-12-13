package egress

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalManifestBeforePrivateOllama(t *testing.T) {
	for _, v := range []struct {
		response string
		ok       bool
	}{{`{"model_info":{"general.architecture":"qwen2"}}`, true}, {`{"model_info":{"x":"y"},"remote_host":"example.org"}`, false}, {`{}`, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/show" {
				t.Fatal(r.URL.Path)
			}
			b, _ := io.ReadAll(r.Body)
			if string(b) != `{"model":"test"}` {
				t.Error("model manifest request included unexpected fields")
			}
			io.WriteString(w, v.response)
		}))
		e := New().VerifyLocal(context.Background(), config.Model{URL: srv.URL, Model: "test", Protocol: "ollama", Local: true})
		srv.Close()
		if (e == nil) != v.ok {
			t.Fatal(e)
		}
	}
}
func TestRemoteDecisionerAllWireFormats(t *testing.T) {
	verdict := `{"tier":"coding","confidence":0.99,"reason":"Implementation"}`
	for _, p := range []string{"chat", "responses", "anthropic", "gemini", "ollama"} {
		t.Run(p, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var o O
				json.NewDecoder(r.Body).Decode(&o)
				if p == "gemini" {
					if ir.Obj(o["generationConfig"])["responseJsonSchema"] == nil {
						t.Error("no schema")
					}
				} else if p == "anthropic" {
					if ir.Obj(o["tool_choice"])["name"] != "route" {
						t.Error("no tool choice")
					}
				} else if p == "chat" && o["response_format"] == nil || p == "ollama" && o["format"] == nil || p == "responses" && o["text"] == nil {
					t.Error("no schema")
				}
				q, _ := json.Marshal(verdict)
				switch p {
				case "chat":
					fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, q)
				case "responses":
					fmt.Fprintf(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":%s}]}]}`, q)
				case "anthropic":
					fmt.Fprintf(w, `{"content":[{"type":"tool_use","name":"route","input":%s}]}`, verdict)
				case "gemini":
					fmt.Fprintf(w, `{"candidates":[{"content":{"parts":[{"text":%s}]}}]}`, q)
				case "ollama":
					fmt.Fprintf(w, `{"message":{"content":%s}}`, q)
				}
			}))
			defer srv.Close()
			s, e := New().Classify(context.Background(), config.Model{URL: srv.URL, Model: "m", Protocol: p}, "implement a queue", "")
			if e != nil || !strings.Contains(s, `"tier":"coding"`) {
				t.Fatal(s, e)
			}
		})
	}
}
func TestDecisionerStrictTextFallback(t *testing.T) {
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(422)
			return
		}
		var q O
		json.NewDecoder(r.Body).Decode(&q)
		if q["response_format"] != nil {
			t.Fatal(q)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"not JSON"}}]}`)
	}))
	defer s.Close()
	v, e := New().Classify(context.Background(), config.Model{Model: "m", Protocol: "chat", URL: s.URL}, "test", "")
	if n != 2 || e != nil || v != "not JSON" {
		t.Fatal(n, v, e)
	}
}
