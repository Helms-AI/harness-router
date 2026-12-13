package ingress_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/telemetry"
	"gopkg.in/yaml.v3"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type obj = map[string]any

func upstream(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}
func backend(url, proto string) config.Model {
	return config.Model{URL: url, Model: "fixture", Protocol: proto, MaxContext: 100000, Tools: true, Vision: true, Reasoning: true, Local: true}
}
func system(t *testing.T, models map[string]config.Model, ids ...string) (*ingress.Server, *httptest.Server) {
	t.Helper()
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	c.Models = models
	c.Decision = []string{ids[0]}
	for k := range c.Tiers {
		c.Tiers[k] = ids
	}
	c.Tiers["private"] = nil
	for _, id := range ids {
		if models[id].Local {
			c.Tiers["private"] = append(c.Tiers["private"], id)
		}
	}
	home := t.TempDir()
	s := fixtureConfig(t, home, c)
	store, e := telemetry.Open(home, false)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { store.Close() })
	api := ingress.New(s, home, "test-bearer", store)
	front := httptest.NewServer(api)
	t.Cleanup(front.Close)
	return api, front
}
func call(t *testing.T, front *httptest.Server, path string, o any) (int, http.Header, []byte) {
	t.Helper()
	b, _ := json.Marshal(o)
	r, _ := http.NewRequest("POST", front.URL+path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer test-bearer")
	r.Header.Set("Content-Type", "application/json")
	res, e := front.Client().Do(r)
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	body, e := io.ReadAll(res.Body)
	if e != nil {
		t.Fatal(e)
	}
	return res.StatusCode, res.Header, body
}
func chat(prompt string) obj {
	return obj{"model": "coding", "messages": []obj{{"role": "user", "content": prompt}}}
}
func TestNativeSSEAndTokenCounting(t *testing.T) {
	for _, p := range []struct{ proto, path, wire string }{
		{"anthropic", "/v1/messages", "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\"}}\r\n\r\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
		{"responses", "/v1/responses", "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"},
		{"chat", "/v1/chat/completions", ": keepalive\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n"},
		{"gemini", "/v1beta/models/coding:streamGenerateContent", "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n"},
	} {
		t.Run(p.proto, func(t *testing.T) {
			up := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "count_tokens") {
					var v obj
					json.NewDecoder(r.Body).Decode(&v)
					if v["tools"] == nil {
						t.Error("tool schema lost")
					}
					io.WriteString(w, `{"input_tokens":37}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				for _, f := range []string{p.wire[:10], p.wire[10:]} {
					io.WriteString(w, f)
					w.(http.Flusher).Flush()
				}
			})
			_, front := system(t, map[string]config.Model{"p/m": backend(up.URL, p.proto)}, "p/m")
			r := chat("hello")
			r["stream"] = true
			r["input"] = "hello"
			r["contents"] = []obj{{"role": "user", "parts": []obj{{"text": "hello"}}}}
			code, h, b := call(t, front, p.path, r)
			if code != 200 || h.Get("Content-Type") != "text/event-stream; charset=utf-8" || string(b) != p.wire {
				t.Fatalf("%d, %v, %q", code, h, b)
			}
			if p.proto == "anthropic" {
				r["tools"] = []obj{{"name": "read", "input_schema": obj{"type": "object"}}}
				code, _, b = call(t, front, "/v1/messages/count_tokens", r)
				if code != 200 || !bytes.Contains(b, []byte("37")) {
					t.Fatalf("%d %s", code, b)
				}
			}
		})
	}
}
func TestCapabilityFilteredFailoverAndHandoff(t *testing.T) {
	var first, second, excluded atomic.Int32
	skip := upstream(t, func(w http.ResponseWriter, r *http.Request) { excluded.Add(1); w.WriteHeader(500) })
	busy := upstream(t, func(w http.ResponseWriter, r *http.Request) { first.Add(1); w.WriteHeader(429) })
	ok := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		b, _ := io.ReadAll(r.Body)
		for _, bad := range []string{"thinking", "signature", "cache_control", "input_schema"} {
			if bytes.Contains(b, []byte(bad)) {
				t.Errorf("unsanitized: %s", bad)
				w.WriteHeader(400)
				return
			}
		}
		if !bytes.Contains(b, []byte("tool_call_id")) || !bytes.Contains(b, []byte("lookup")) {
			t.Errorf("tool history lost: %s", b)
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"id":"r","choices":[{"message":{"role":"assistant","content":"result"},"finish_reason":"stop"}]}`)
	})
	no := backend(skip.URL, "chat")
	no.Tools = false
	_, front := system(t, map[string]config.Model{"no": no, "a": backend(busy.URL, "anthropic"), "b": backend(ok.URL, "chat")}, "no", "a", "b")
	body := obj{"model": "coding", "tools": []obj{{"name": "lookup", "input_schema": obj{"type": "object", "properties": obj{}}}}, "messages": []obj{{"role": "user", "content": "look it up"}, {"role": "assistant", "content": []obj{{"type": "thinking", "thinking": "opaque", "signature": "opaque"}, {"type": "tool_use", "id": "call1", "name": "lookup", "input": obj{}, "cache_control": obj{"type": "ephemeral"}}}}, {"role": "user", "content": []obj{{"type": "tool_result", "tool_use_id": "call1", "content": "found"}}}}}
	code, _, b := call(t, front, "/v1/messages", body)
	if code != 200 || first.Load() != 1 || second.Load() != 1 || excluded.Load() != 0 || !bytes.Contains(b, []byte("result")) {
		t.Fatalf("%d %s, hits %d %d %d", code, b, excluded.Load(), first.Load(), second.Load())
	}
}
func TestPreByteDisconnectRetriesButMidStreamDoesNot(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			var n atomic.Int32
			broken := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				conn, b, _ := w.(http.Hijacker).Hijack()
				defer conn.Close()
				fmt.Fprint(b, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: 999\r\n\r\n")
				if commit {
					fmt.Fprint(b, "data: first\n\n")
				}
				b.Flush()
			})
			good := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: next\n\n")
			})
			_, front := system(t, map[string]config.Model{"a": backend(broken.URL, "chat"), "b": backend(good.URL, "chat")}, "a", "b")
			v := chat("go")
			v["stream"] = true
			_, _, b := call(t, front, "/v1/chat/completions", v)
			if commit && (n.Load() != 0 || string(b) != "data: first\n\n") || !commit && (n.Load() != 1 || string(b) != "data: next\n\n") {
				t.Fatal(n.Load(), string(b))
			}
		})
	}
}
func TestAuthWorkspacePrivacyAndOverrides(t *testing.T) {
	var localCalls, cloudCalls atomic.Int32
	cloud := upstream(t, func(w http.ResponseWriter, r *http.Request) { cloudCalls.Add(1); w.WriteHeader(500) })
	local := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		localCalls.Add(1)
		b, _ := io.ReadAll(r.Body)
		if bytes.Contains(b, []byte("@local")) {
			t.Error("tag reached backend")
		}
		fmt.Fprint(w, `{"id":"ok","choices":[{"message":{"content":"done"}}]}`)
	})
	m := backend(cloud.URL, "chat")
	m.Local = false
	api, front := system(t, map[string]config.Model{"cloud/m": m, "local/m": backend(local.URL, "chat")}, "cloud/m", "local/m")
	c := api.Config.Load()
	c.Decision = []string{"cloud/m"}
	c.Tiers["private"] = []string{"local/m"}
	root := t.TempDir()
	work := filepath.Join(root, "src")
	os.Mkdir(work, 0700)
	os.Mkdir(filepath.Join(root, ".git"), 0700)
	c.PrivatePaths = []string{root}
	code, _, b := call(t, front, "/_router/context", obj{"cwd": work})
	if code != 200 {
		t.Fatal(string(b))
	}
	var ws ingress.Workspace
	json.Unmarshal(b, &ws)
	canonical, _ := filepath.EvalSymlinks(root)
	if ws.Repo != "" {
		t.Fatalf("child directory disclosed its parent repository: %+v", ws)
	}
	localRepo, err := api.Register(root)
	if err != nil || localRepo.Repo != canonical {
		t.Fatalf("repository at cwd: %+v, %v", localRepo, err)
	}
	c.PrivatePaths = []string{canonical}
	for _, q := range []string{"@local summarize", "@cloud password=examplesecret"} {
		v := chat(q)
		v["model"] = "cloud/m"
		code, _, b = call(t, front, "/h/claude/w/"+ws.ID+"/v1/chat/completions", v)
		if code != 200 {
			t.Fatal(string(b))
		}
	}
	if localCalls.Load() != 2 || cloudCalls.Load() != 0 {
		t.Fatal(localCalls.Load(), cloudCalls.Load())
	}
	r, _ := http.NewRequest("GET", front.URL+"/v1/models", nil)
	res, _ := front.Client().Do(r)
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatal(res.StatusCode)
	}
	r.Header.Set("Authorization", "Bearer test-bearer")
	r.Host = "example.org"
	res, _ = front.Client().Do(r)
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal(res.StatusCode)
	}
}
func TestDecisionerHTTPDeadlineRecovery(t *testing.T) {
	var modelCount atomic.Int32
	hang := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	})
	good := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		modelCount.Add(1)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	api, front := system(t, map[string]config.Model{"decision": backend(hang.URL, "chat"), "good": backend(good.URL, "chat")}, "good")
	api.Config.Load().Decision = []string{"decision"}
	v := chat("Help me decide")
	v["model"] = "auto"
	start := time.Now()
	code, _, b := call(t, front, "/v1/chat/completions", v)
	if code != 200 || time.Since(start) >= 2*time.Second || modelCount.Load() != 1 {
		t.Fatal(code, time.Since(start), string(b))
	}
	code, _, b = call(t, front, "/_router/test-route", obj{"prompt": "@reasoning hello"})
	if code != 200 || modelCount.Load() != 1 || !bytes.Contains(b, []byte("reasoning")) {
		t.Fatal(code, string(b))
	}
}
func TestConfigurationReloadIsAtomic(t *testing.T) {
	s := new(config.Store)
	old := config.Defaults()
	s.Store(old)
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "config.yaml"), []byte("unknown_field: nope"), 0600)
	if s.Reload(home) == nil || s.Load() != old {
		t.Fatal("invalid reload replaced active config")
	}
}

var _ = context.Background

func TestUITicketRequiresAuthenticatedExistingWorkspace(t *testing.T) {
	_, front := system(t, map[string]config.Model{"fixture": backend("http://127.0.0.1:1", "chat")}, "fixture")
	const ticketPath = "/_router/ui/ticket"
	work := t.TempDir()
	for _, q := range []any{nil, obj{}, obj{"cwd": ""}, obj{"cwd": "."}, obj{"cwd": filepath.Join(work, "absent")}, obj{"cwd": work, "scope": "all"}} {
		if code, _, _ := call(t, front, ticketPath, q); code != http.StatusBadRequest {
			t.Fatalf("ticket request without a valid scope returned %d", code)
		}
	}
	body, err := json.Marshal(obj{"cwd": work})
	if err != nil {
		t.Fatal(err)
	}
	res, err := front.Client().Post(front.URL+ticketPath, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated ticket status %d", res.StatusCode)
	}
	code, _, response := call(t, front, ticketPath, obj{"cwd": work})
	var issued struct {
		Scoped bool
		Ticket string
	}
	if err := json.Unmarshal(response, &issued); err != nil || code != 200 || !issued.Scoped || len(issued.Ticket) != 64 {
		t.Fatalf("scoped ticket returned %d, %v", code, err)
	}
}

// Fixtures supply a simulated successful setup. The native-turn integration
// test separately exercises the real decision-model request and verdict.
func fixtureConfig(t testing.TB, home string, c *config.Config) *config.Store {
	t.Helper()
	raw, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	fixtureAttest(t, home)
	s := new(config.Store)
	if err = s.Reload(home); err != nil {
		t.Fatal(err)
	}
	return s
}

func fixtureAttest(t testing.TB, home string) {
	t.Helper()
	if err := config.CompleteSetup(home, "", config.Model{}, func(c *config.Config) error { return c.Validate() }); err != nil {
		t.Fatal(err)
	}
}

func TestTextGatewayModelListIncludesOnlyReachableTextIDs(t *testing.T) {
	models := map[string]config.Model{
		"text":             backend("http://127.0.0.1:11434", "ollama"),
		"voter":            {URL: "http://127.0.0.1:11434", Protocol: "systemone", Model: "tev1:4b", Local: true},
		config.MingModelID: config.MingModel(),
	}
	api, front := system(t, models, "text")
	snap, err := api.Config.WorkTypesFor(api.Home, "")
	if err != nil {
		t.Fatal(err)
	}
	text := config.WorkType{ID: "translate", Name: "Translate", Description: "Translate a sentence.", Enabled: true, Capability: config.TextGeneration, Candidates: []config.WorkCandidate{{Model: "text"}}}
	picture := config.WorkType{ID: "poster", Name: "Poster", Description: "Create a poster.", Enabled: true, Capability: config.ImageGeneration, Candidates: []config.WorkCandidate{{Model: config.MingModelID}}}
	disabled := text
	disabled.ID, disabled.Name, disabled.Enabled = "draft", "Draft", false
	if _, err = api.Config.SaveWorkTypesFor(api.Home, "", snap.Revision, []config.WorkType{text, picture, disabled}); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, front.URL+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-bearer")
	res, err := front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		Object string
		Data   []struct {
			ID, Object string
			OwnedBy    string `json:"owned_by"`
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || res.StatusCode != 200 || body.Object != "list" {
		t.Fatal("unexpected catalog", res.StatusCode, err)
	}
	var ids []string
	for _, m := range body.Data {
		if m.Object != "model" || m.OwnedBy != "harness-router" {
			t.Fatal("changed compatibility metadata")
		}
		ids = append(ids, m.ID)
	}
	want := []string{"auto", "coding", "default", "large_context", "private", "reasoning", "text", "translate", "trivial"}
	if !slices.Equal(ids, want) {
		t.Fatalf("listed %q; want %q", ids, want)
	}
}
