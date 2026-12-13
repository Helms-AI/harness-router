package ingress_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/router"
	"gopkg.in/yaml.v3"
)

func TestLiveVerifiedNativeTurn(t *testing.T) {
	base := os.Getenv("HARNESS_ROUTER_LIVE_SYSTEMONE_URL")
	if base == "" {
		t.Skip("set HARNESS_ROUTER_LIVE_SYSTEMONE_URL for a local Ollama with Tev1 and a generation model")
	}
	c := config.Defaults()
	id := c.Tiers["default"][0]
	m := c.Models[id]
	m.URL = base
	api, front := system(t, map[string]config.Model{id: m}, id)
	t.Cleanup(api.Close)
	c = api.Config.Load()
	c.RoutingMode = "provider_first"
	model := os.Getenv("HARNESS_ROUTER_LIVE_SYSTEMONE_MODEL")
	if model == "" {
		model = "tev1:4b"
	}
	c.Models["local-decision"] = config.Model{Model: model, URL: base, Protocol: "systemone", Local: true, MaxContext: 32768}
	c.Decision = []string{"local-decision"}
	c.Rules = []config.Rule{{Name: "Convert one supplied word to uppercase", Enabled: true, Keywords: []string{"uppercase"}, Target: id}}
	body, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(api.Home, "config.yaml"), body, 0600); err != nil {
		t.Fatal(err)
	}
	err = config.CompleteSetup(api.Home, "", config.Model{}, func(c *config.Config) error {
		return router.VerifyDecisionModels(context.Background(), c, egress.New())
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = api.Config.Reload(api.Home); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	for _, tc := range []struct{ harness, prompt, action string }{
		{"claude-code", "Convert the word cat to uppercase. Reply with just the word.", router.Local},
		{"codex", "Write a Go function that checks whether a word is uppercase.", router.Provider},
		{"codex", "@private explain the difference between two indices.", router.Block},
	} {
		code, _, b := call(t, front, "/_router/native-turn", ingress.NativeTurn{Version: 1, Harness: tc.harness, Cwd: cwd, Prompt: tc.prompt})
		var result ingress.NativeResult
		if code != 200 || json.Unmarshal(b, &result) != nil || result.Version != 1 || tc.action != result.Action {
			t.Fatalf("%s: %d %s", tc.harness, code, b)
		}
		if tc.action == router.Local && !strings.Contains(result.Text, "CAT") {
			t.Fatalf("local model did not execute the approved task: %s", b)
		}
	}
}

func TestLiveLocalGateway(t *testing.T) {
	base := os.Getenv("HARNESS_ROUTER_LIVE_DECISION_URL")
	if base == "" {
		t.Skip("requires a direct, running Ollama engine")
	}
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	id := c.Decision[0]
	m := c.Models[id]
	m.URL = base
	_, front := system(t, map[string]config.Model{id: m}, id)
	for _, tc := range []struct {
		name, path string
		body       obj
		field      string
	}{
		{"chat", "/v1/chat/completions", obj{"model": "private", "messages": []obj{{"role": "user", "content": "Reply with the single word hello."}}, "max_tokens": 8}, "choices"},
		{"messages", "/v1/messages", obj{"model": "private", "messages": []obj{{"role": "user", "content": "Reply with the single word hello."}}, "max_tokens": 8}, "content"},
		{"responses", "/v1/responses", obj{"model": "private", "input": "Reply with the single word hello.", "max_output_tokens": 8}, "output"},
		{"gemini", "/v1beta/models/private:generateContent", obj{"contents": []obj{{"role": "user", "parts": []obj{{"text": "Reply with the single word hello."}}}}, "generationConfig": obj{"maxOutputTokens": 8}}, "candidates"},
		{"count", "/v1/messages/count_tokens", obj{"model": "private", "messages": []obj{{"role": "user", "content": "How many tokens with tools?"}}, "tools": []obj{{"name": "read", "description": "Read a local file", "input_schema": obj{"type": "object", "properties": obj{"path": obj{"type": "string"}}}}}}, "input_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, b := call(t, front, tc.path, tc.body)
			var out obj
			if code != 200 || json.Unmarshal(b, &out) != nil || out[tc.field] == nil {
				t.Fatalf("%d: %s", code, b)
			}
			if tc.name == "count" {
				if n, _ := out[tc.field].(float64); n < 8 {
					t.Fatalf("invalid count: %s", b)
				}
				return
			}
			p := tc.path
			if tc.name == "gemini" {
				p = "/v1beta/models/private:streamGenerateContent"
			} else {
				tc.body["stream"] = true
			}
			code, h, b := call(t, front, p, tc.body)
			if code != 200 || !bytes.Contains([]byte(h.Get("Content-Type")), []byte("text/event-stream")) || !bytes.Contains(bytes.ToLower(b), []byte("hello")) {
				t.Fatalf("%d %s %s", code, h.Get("Content-Type"), b)
			}
		})
	}
}
