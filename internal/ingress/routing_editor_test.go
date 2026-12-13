package ingress_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/router"
	"gopkg.in/yaml.v3"
)

// Exercise the session exchange, editor and next inference request through the
// same ingress handler and config store as the daemon.
func TestDashboardRoutingEditor(t *testing.T) {
	var first, second atomic.Int32
	response := func(calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"fixture","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
		}
	}
	upA, upB := upstream(t, response(&first)), upstream(t, response(&second))
	a := backend(upA.URL, "chat")
	a.KeyEnv = "PRIVATE_PROVIDER_KEY_NAME"
	t.Setenv(a.KeyEnv, "fixture")
	server, front := system(t, map[string]config.Model{"a": a, "b": backend(upB.URL, "chat")}, "a", "b")
	t.Cleanup(server.Close)
	c := server.Config.Load()
	c.Decision = []string{"a"}
	c.DecisionPrompt = "Private decision instructions"
	yml, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(server.Home, "config.yaml")
	if err := os.WriteFile(file, yml, 0600); err != nil {
		t.Fatal(err)
	}
	fixtureAttest(t, server.Home)
	if err := server.Config.Reload(server.Home); err != nil {
		t.Fatal(err)
	}
	var session struct{ View string }
	req := func(method, path, body, origin, media string, expected int) []byte {
		t.Helper()
		r, err := http.NewRequest(method, front.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer test-bearer")
		if session.View != "" {
			r.Header.Set("X-Harness-Router-View", session.View)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if media != "" {
			r.Header.Set("Content-Type", media)
		}
		resp, err := front.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != expected {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
		}
		return b
	}
	encode := func(v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	origin := front.URL
	const api = "/api/routing"
	const preview = api + "/preview"
	const media = "application/json"
	req("GET", api, "", "", "", 401)
	req("PUT", api, "{}", origin, media, 401)
	req("POST", preview, "{}", origin, media, 401)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	front.Client().Jar = jar
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := server.UI.MintTicket(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(req("POST", "/_router/ui/exchange", encode(obj{"ticket": ticket}), origin, media, 200), &session); err != nil {
		t.Fatal(err)
	}
	data := req("GET", api, "", "", "", 200)
	var snapshot config.RoutingSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	var shape map[string]any
	if err := json.Unmarshal(data, &shape); err != nil {
		t.Fatal(err)
	}
	activation, _ := shape["activation"].(map[string]any)
	if len(shape) != 13 || activation["status"] != "applied" || activation["active_revision"] != snapshot.Revision || shape["routing_mode"] != "tier_first" || shape["scope"] != "global" || shape["workspace"] != workspace || shape["has_override"] != false || len(snapshot.Models) != 2 || snapshot.Rules == nil || bytes.Contains(data, []byte(a.KeyEnv)) || bytes.Contains(data, []byte(c.DecisionPrompt)) || bytes.Contains(data, []byte(upA.URL)) {
		t.Fatal("unexpected dashboard projection", string(data))
	}
	for _, route := range []struct{ method, path string }{{"PUT", api}, {"POST", preview}, {"DELETE", api + "?scope=workspace"}} {
		for _, badOrigin := range []string{"", "null", "http://localhost:1", origin + "/", "https" + strings.TrimPrefix(origin, "http")} {
			req(route.method, route.path, "{}", badOrigin, media, 403)
		}
		req(route.method, route.path, "{}", origin, "text/plain", 415)
		req(route.method, route.path, "{} {}", origin, media, 400)
		req(route.method, route.path, `{"token":"unexpected"}`, origin, media, 400)
		req(route.method, route.path, strings.Repeat(" ", (1<<20)+1)+"{}", origin, media, 413)
	}
	req("PUT", api, encode(obj{"tiers": snapshot.Tiers, "rules": []any{}}), origin, media, 400)
	req("PUT", api, encode(obj{"revision": snapshot.Revision, "tiers": snapshot.Tiers}), origin, media, 400)
	req("PUT", api, encode(obj{"revision": snapshot.Revision, "rules": []any{}}), origin, media, 400)
	rule := config.Rule{Name: "Review", Enabled: true, Harness: "codex", Keywords: []string{"review"}, Target: "coding"}
	snapshot.Tiers["coding"] = []string{"b", "a"}
	for _, query := range []string{"?scope=other", "?scope=", "?scope=global&scope=workspace", "?cwd=/other", "?scope=workspace&cwd=/other"} {
		req("GET", api+query, "", "", "", 400)
	}
	req("DELETE", api, encode(obj{"revision": snapshot.Revision}), origin, media, 400)
	sibling := t.TempDir()
	rule.Workspace = workspace
	rules := []config.Rule{rule}
	body := obj{"tiers": snapshot.Tiers, "rules": rules, "prompt": "review my work", "harness": "codex", "cwd": sibling}
	req("POST", preview, encode(body), origin, media, 403)
	delete(body, "cwd")
	rules[0].Workspace = sibling
	req("POST", preview, encode(body), origin, media, 403)
	req("PUT", api, encode(obj{"rules": rules, "tiers": snapshot.Tiers, "revision": snapshot.Revision}), origin, media, 403)
	rules[0].Workspace = workspace
	var decision router.Decision
	for _, trial := range []struct{ prompt, stage, tier, matched string }{
		{"review my work", "A", "coding", "Review"},
		{"please explain these findings", "B", "", ""},
		{"@private review my work", "A", "private", ""},
	} {
		body["prompt"] = trial.prompt
		decision = router.Decision{}
		if err := json.Unmarshal(req("POST", preview, encode(body), origin, media, 200), &decision); err != nil {
			t.Fatal(err)
		}
		if decision.Stage != trial.stage || decision.Tier != trial.tier || decision.MatchedRule != trial.matched {
			t.Fatalf("preview %+v", decision)
		}
	}
	if first.Load() != 0 || second.Load() != 0 || len(server.Config.Load().Rules) != 0 {
		t.Fatal("preview published a rule or contacted a backend")
	}
	stored, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(stored, yml) {
		t.Fatal("preview wrote to config", err)
	}
	// Save a global rule, then override its destination for one workspace.
	rules[0].Workspace = ""
	update := obj{"tiers": snapshot.Tiers, "rules": rules, "revision": snapshot.Revision}
	encoded := req("PUT", api, encode(update), origin, media, 200)
	var saved config.RoutingSnapshot
	if err := json.Unmarshal(encoded, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Revision == snapshot.Revision || len(saved.Rules) != 1 {
		t.Fatal("save did not update revision and rule")
	}
	req("PUT", api, encode(update), origin, media, 409)
	const scoped = api + "?scope=workspace"
	readSettings := func(data []byte) config.RoutingSnapshot {
		t.Helper()
		var snap config.RoutingSnapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}
	inherited := readSettings(req("GET", scoped, "", "", "", 200))
	if inherited.HasOverride || len(inherited.Rules) != 1 || inherited.Revision != saved.Revision {
		t.Fatalf("workspace should inherit global save: %+v", inherited)
	}
	rules[0].Target = "a"
	update["revision"] = saved.Revision
	override := readSettings(req("PUT", scoped, encode(update), origin, media, 200))
	if !override.HasOverride || override.Rules[0].Target != "a" {
		t.Fatal("workspace save did not apply")
	}
	current := readSettings(req("GET", api, "", "", "", 200))
	if current.HasOverride || current.Rules[0].Target != "coding" {
		t.Fatal("workspace save changed the global default")
	}
	route := func(path string, expectFirst, expectSecond int32) {
		t.Helper()
		chatBody := chat("review the new draft")
		chatBody["model"] = "auto"
		if status, _, body := call(t, front, path, chatBody); status != 200 {
			t.Fatalf("post-save inference: %d %s", status, body)
		}
		if first.Load() != expectFirst || second.Load() != expectSecond {
			t.Fatalf("unexpected model: first=%d second=%d", first.Load(), second.Load())
		}
	}
	endpoint := func(dir string) string {
		t.Helper()
		ctx, err := server.Register(dir)
		if err != nil {
			t.Fatal(err)
		}
		return "/h/codex/w/" + ctx.ID + "/v1/chat/completions"
	}
	workspaceEndpoint := endpoint(workspace)
	route(workspaceEndpoint, 1, 0)
	route(endpoint(sibling), 1, 1)
	route("/h/codex/v1/chat/completions", 1, 2)
	req("DELETE", scoped, encode(obj{"revision": saved.Revision}), origin, media, 409)
	req("DELETE", scoped, "{}", origin, media, 400)
	reset := readSettings(req("DELETE", scoped, encode(obj{"revision": override.Revision}), origin, media, 200))
	if reset.HasOverride || reset.Rules[0].Target != "coding" {
		t.Fatal("reset did not restore the global rule")
	}
	route(workspaceEndpoint, 1, 3)
	update["revision"] = reset.Revision
	update["rules"] = []config.Rule{}
	req("PUT", api, encode(update), origin, media, 200)
	if len(server.Config.Load().Rules) != 0 {
		t.Fatal("explicit empty rules did not clear rules")
	}
}

func TestRoutingSaveDuringActiveInferenceStream(t *testing.T) {
	resume := make(chan struct{})
	resumed := sync.OnceFunc(func() { close(resume) })
	defer resumed()
	up := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"before\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"after\"}}]}\n\ndata: [DONE]\n\n")
	})
	service, front := system(t, map[string]config.Model{"local": backend(up.URL, "chat")}, "local")
	t.Cleanup(service.Close)
	raw, err := yaml.Marshal(service.Config.Load())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(service.Home, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	body := chat("stream a reply")
	body["stream"] = true
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, "POST", front.URL+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer test-bearer")
	res, err := front.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	stream := bufio.NewReader(res.Body)
	line, err := stream.ReadString('\n')
	if err != nil || !strings.Contains(line, "before") {
		t.Fatalf("initial stream frame: %q, %v", line, err)
	}
	draft, err := service.Config.Routing(service.Home)
	if err != nil {
		t.Fatal(err)
	}
	draft.Rules = []config.Rule{{Name: "New rule", Enabled: true, Harness: "claude", Target: "local"}}
	if _, err := service.Config.SaveRouting(service.Home, draft.Revision, draft.RoutingSettings); err != nil {
		t.Fatal(err)
	}
	resumed()
	rest, err := io.ReadAll(stream)
	if err != nil || !bytes.Contains(rest, []byte("after")) || !bytes.Contains(rest, []byte("[DONE]")) {
		t.Fatalf("stream after save: %q, %v", rest, err)
	}
}
