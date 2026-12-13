package ingress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/harnesses"
	"github.com/Helms-AI/harness-router/internal/sessions"
	"github.com/Helms-AI/harness-router/internal/telemetry"
	"gopkg.in/yaml.v3"
)

type intentDriver struct {
	mu     sync.Mutex
	calls  map[string][]string
	answer func(string, string) string
}

type intentConversation struct {
	owner     *intentDriver
	model, id string
}

func (d *intentDriver) Open(_ context.Context, s sessions.Spec) (sessions.Conversation, error) {
	return &intentConversation{d, s.Target.Model, s.SessionID}, nil
}
func (c *intentConversation) ID() string { return c.id }
func (c *intentConversation) Close()     {}
func (c *intentConversation) Run(_ context.Context, p string, _ sessions.Hooks) (sessions.Completion, error) {
	c.owner.mu.Lock()
	defer c.owner.mu.Unlock()
	c.owner.calls[c.model] = append(c.owner.calls[c.model], p)
	out := "answer from " + c.model
	if c.owner.answer != nil {
		out = c.owner.answer(c.model, p)
	}
	return sessions.Completion{Final: out, Model: c.model}, nil
}
func (d *intentDriver) inputs(target string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls[target]...)
}

type intentFixture struct {
	t   *testing.T
	s   *Server
	cwd string
	d   *intentDriver
	m   *sessions.Manager
}

func newIntentFixture(t *testing.T, voters []config.Model, rules []config.Rule, verified bool, answer func(string, string) string) *intentFixture {
	t.Helper()
	home := t.TempDir()
	cwd, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	cfg := config.Defaults()
	cfg.RoutingMode = "provider_first"
	cfg.Decision = nil
	if len(voters) == 0 {
		voters = []config.Model{{Protocol: "systemone", URL: "http://127.0.0.1:1", Model: "test"}}
	}
	for i, v := range voters {
		id := fmt.Sprintf("voter%d", i)
		cfg.Models[id] = v
		cfg.Decision = append(cfg.Decision, id)
	}
	cfg.Rules = rules
	cfg.DecisionTimeout = 700
	b, e := yaml.Marshal(cfg)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(home, "config.yaml"), b, 0600); e != nil {
		t.Fatal(e)
	}
	if verified {
		if e = config.CompleteSetup(home, "", config.Model{}, func(c *config.Config) error { return c.Validate() }); e != nil {
			t.Fatal(e)
		}
	}
	store := new(config.Store)
	if e = store.Reload(home); e != nil {
		t.Fatal(e)
	}
	log, e := telemetry.Open(home, false)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = log.Close() })
	s := New(store, home, "fixture", log)
	t.Cleanup(s.Close)
	d := &intentDriver{calls: map[string][]string{}, answer: answer}
	inv, e := s.nativeInventory()
	if e != nil {
		t.Fatal(e)
	}
	m, e := sessions.Open(home, sessions.Options{Authorize: s.authorizeNative, Driver: d, Resolve: func(_ context.Context, cwd, id string) (sessions.Target, error) {
		profiles, e := inv.Profiles(cwd, "workspace")
		if e != nil {
			return sessions.Target{}, e
		}
		p, ok := profiles.Profiles[id]
		if !ok {
			return sessions.Target{}, fmt.Errorf("%w: unknown harness profile", sessions.ErrUnavailable)
		}
		return sessions.Target{Kind: p.Kind, Model: id}, nil
	}})
	if e != nil {
		t.Fatal(e)
	}
	s.managed.sessions = m
	return &intentFixture{t, s, cwd, d, m}
}
func (f *intentFixture) send(caller, prompt, key string) (int, NativeResult) {
	f.t.Helper()
	b, _ := json.Marshal(NativeTurn{Version: 1, Harness: caller, Cwd: f.cwd, Prompt: prompt, RequestID: key})
	q := httptest.NewRequest("POST", "http://localhost/_router/native-turn", bytes.NewReader(b))
	q.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, q)
	var ans NativeResult
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
		f.t.Fatal(w.Code, err)
	}
	return w.Code, ans
}
func (f *intentFixture) run(targets []string, prompt string) *sessions.Group {
	f.t.Helper()
	r, e := f.m.Do(context.Background(), f.cwd, sessions.Request{Op: "fanout", Targets: targets, Prompt: prompt})
	if e != nil {
		f.t.Fatal(e)
	}
	return f.finish(r.Group.ID)
}
func (f *intentFixture) finish(id string) *sessions.Group {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var cursor uint64
	for ctx.Err() == nil {
		page, e := f.m.Do(ctx, f.cwd, sessions.Request{Op: "events", ID: id, After: cursor, WaitMS: 100})
		if e != nil {
			f.t.Fatal(e)
		}
		cursor = page.Next
		if page.Done {
			r, e := f.m.Do(ctx, f.cwd, sessions.Request{Op: "results", ID: id})
			if e != nil || r.Group == nil {
				f.t.Fatal(e, r)
			}
			return r.Group
		}
	}
	f.t.Fatal("group did not finish")
	return nil
}
func (f *intentFixture) profile(id string, p harnesses.Profile) {
	f.t.Helper()
	h, e := f.s.nativeInventory()
	if e != nil {
		f.t.Fatal(e)
	}
	pr, e := h.Profiles(f.cwd, "workspace")
	if e != nil {
		f.t.Fatal(e)
	}
	if _, e = h.SetProfile(context.Background(), f.cwd, "workspace", pr.Revision, id, &p); e != nil {
		f.t.Fatal(e)
	}
}

var groupName = regexp.MustCompile(`fan_[a-z0-9]+`)

func TestNaturalNativeIntentChecksSetupNamesAndOrdinaryTurns(t *testing.T) {
	f := newIntentFixture(t, nil, nil, false, nil)
	if n, _ := f.send("codex", "Start a new Claude Code session", "before"); n != 412 {
		t.Fatalf("unverified start %d", n)
	}
	if e := config.CompleteSetup(f.s.Home, "", config.Model{}, func(c *config.Config) error { return c.Validate() }); e != nil {
		t.Fatal(e)
	}
	if e := f.s.Config.Reload(f.s.Home); e != nil {
		t.Fatal(e)
	}
	for _, ordinary := range []string{"Use a map to index items.", "Use a variable to represent a native session.", "Use a rubric to review this prompt: improve its clarity.", "Document the command ‘ask Claude to review it’.", "`Ask Codex to edit this file`", "> Use Claude to edit", "How can I start a Claude Code session?", "Do not ask Claude to edit anything."} {
		n, r := f.send("codex", ordinary, "")
		if n != 200 || r.Action != "provider" {
			t.Errorf("ordinary turn %q: %+v", ordinary, r)
		}
	}
	if n, r := f.send("codex", "Start a new Claude Code session", "start"); n != 200 || r.Action != "local" || !strings.Contains(r.Text, "claude native session ses_") {
		t.Fatal(n, r)
	}
	if _, dup := f.send("codex", "Use Claude, Codex and Codex to run checks.", "duplicate"); dup.Action != "block" {
		t.Fatal(dup)
	}
	f.profile("lab-review", harnesses.Profile{Kind: "codex", Description: "Review another approach."})
	cmd := "Use Claude Code, Lab Review, and missing-peer to execute this prompt: Review file A. Preserve 'Ask Claude to run X'."
	n, r := f.send("codex", cmd, "mixed")
	id := groupName.FindString(r.Text)
	if n != 200 || r.Action != "local" || id == "" || !strings.Contains(r.Text, "missing-peer · failed") || !strings.Contains(r.Text, "unknown harness profile") || !strings.Contains(r.Text, "lab-review · completed") || !strings.Contains(r.Text, "claude · completed") {
		t.Fatal(n, r)
	}
	if _, again := f.send("codex", cmd, "mixed"); groupName.FindString(again.Text) != id {
		t.Fatal("changed group on repeat", again)
	}
	for _, target := range []string{"claude", "lab-review"} {
		got := f.d.inputs(target)
		if len(got) != 1 || got[0] != "Review file A. Preserve 'Ask Claude to run X'." {
			t.Fatal(target, got)
		}
	}
	if len(f.d.inputs("missing-peer")) != 0 || len(f.d.inputs("codex")) != 0 {
		t.Fatal("unavailable target was substituted")
	}
}

func voterModel(s *httptest.Server, local bool) config.Model {
	return config.Model{Protocol: "systemone", URL: s.URL, Model: "fixture", Local: local}
}
func TestNativeChooserUsesCapabilityQuestionsMarginAndFairDeadline(t *testing.T) {
	var slow, tied, last atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		slow.Add(1)
		<-r.Context().Done()
	}))
	defer first.Close()
	tie := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tied.Add(1)
		io.WriteString(w, `{"answers":{"native_0":{"noul":0.92},"native_1":{"noul":0.90},"native_2":{"noul":0.01}}}`)
	}))
	defer tie.Close()
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last.Add(1)
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/systemone" || !bytes.Contains(b, []byte("Code edits and tools are valid")) || bytes.Contains(b, []byte("requiring external tools")) || bytes.Contains(b, []byte("credential-identifier")) {
			t.Errorf("wrong native questions: %s", b)
		}
		io.WriteString(w, `{"answers":{"native_0":{"noul":0.20},"native_1":{"noul":0.99},"native_2":{"noul":0.10}}}`)
	}))
	defer final.Close()
	f := newIntentFixture(t, []config.Model{voterModel(first, false), voterModel(tie, false), voterModel(final, false)}, nil, true, nil)
	f.profile("codex", harnesses.Profile{Kind: "codex", Model: "credential-identifier", Description: "Use this for editing workflows."})
	_, r := f.send("direct", "Choose the best native harness to edit the parser and run its tests.", "auto")
	if r.Action != "local" || !strings.Contains(r.Text, "codex · completed") || slow.Load() != 1 || tied.Load() != 1 || last.Load() != 1 || len(f.d.inputs("codex")) != 1 {
		t.Fatal(r, slow.Load(), tied.Load(), last.Load())
	}
	if len(f.d.inputs("claude"))+len(f.d.inputs("gemini-neon")) != 0 {
		t.Fatal("automatically used more than the selected harness")
	}
}

func TestNativeChooserKeepsInnerPromptAndProfilePrivate(t *testing.T) {
	var remote, local, manifests atomic.Int32
	rv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { remote.Add(1); w.WriteHeader(500) }))
	defer rv.Close()
	lv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			manifests.Add(1)
			io.WriteString(w, `{"capabilities":["decision"],"model_info":{"family":"fixture"}}`)
			return
		}
		local.Add(1)
		var q struct{ Questions map[string]any }
		json.NewDecoder(r.Body).Decode(&q)
		answers := map[string]any{}
		for k := range q.Questions {
			p := .10
			if k == "native_1" {
				p = .98
			}
			answers[k] = map[string]any{"noul": p}
		}
		json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	defer lv.Close()
	private := []config.Rule{{Name: "Claude private work", Enabled: true, Harness: "claude-code", Keywords: []string{"restricted-case"}, Target: "private"}}
	f := newIntentFixture(t, []config.Model{voterModel(rv, false), voterModel(lv, true)}, private, true, nil)
	if _, r := f.send("direct", "Choose the best harness to process restricted-case.", "target-private"); r.Action != "local" || !strings.Contains(r.Text, "gemini-neon · completed") {
		t.Fatal(r)
	}
	if _, r := f.send("direct", "Use Claude Code and Codex to process restricted-case.", "explicit-private"); r.Action != "block" {
		t.Fatal(r)
	}
	f.profile("codex", harnesses.Profile{Kind: "codex", Description: "api_key: UniquePrivateFixture"})
	if _, r := f.send("direct", "Use the best harness to edit ordinary code.", "private-meta"); r.Action != "local" || !strings.Contains(r.Text, "codex · completed") {
		t.Fatal(r)
	}
	if _, r := f.send("direct", "Choose the best harness to inspect @private notes.", "private-caller"); r.Action != "block" {
		t.Fatal(r)
	}
	if remote.Load() != 0 || local.Load() != 2 || manifests.Load() != 2 {
		t.Fatal(remote.Load(), local.Load(), manifests.Load())
	}
}

func TestNativeSynthesisWorksAcrossPartialGroupAndPreservesProvenance(t *testing.T) {
	private := []config.Rule{{Name: "Keep restricted source in this workspace", Enabled: true, Harness: "claude-code", Keywords: []string{"do-not-transfer"}, Target: "private"}}
	f := newIntentFixture(t, nil, private, true, func(target, p string) string {
		if strings.HasPrefix(p, "{") {
			return "synthesis complete"
		}
		if target == "claude" {
			ans := strings.Repeat("α🌀<&", 25000)
			if p == "marked" {
				return ans + "do-not-transfer"
			}
			return ans
		}
		return "short answer from " + target
	})
	g := f.run([]string{"claude", "codex", "no-peer"}, "generate notes")
	if g.Status != "partial" {
		t.Fatal(g.Status)
	}
	result, e := f.s.synthesizeFanout(context.Background(), f.cwd, g.ID, "codex", "Summarize both perspectives.", "synthesis-1")
	if e != nil || result.Group == nil || len(result.Group.Children) != 1 || result.Group.ID == g.ID {
		t.Fatal(result, e)
	}
	newG := f.finish(result.Group.ID)
	if c := newG.Children[0]; c.Final != "synthesis complete" || c.Status != "completed" || c.Target != "codex" {
		t.Fatal(c)
	}
	submitted := f.d.inputs("codex")
	var payload synthesisInput
	p := submitted[len(submitted)-1]
	if len(p) > sessions.MaxPromptBytes || !utf8.ValidString(p) || json.Unmarshal([]byte(p), &payload) != nil || len(payload.Answers) != 2 || payload.ExpectedResponses != 3 || payload.SourceGroup != g.ID || payload.Instructions != "Summarize both perspectives." {
		t.Fatal("malformed/bloated synthesis", len(p))
	}
	if !payload.Answers[0].Excerpt || payload.Answers[0].Harness != "claude" || payload.Answers[0].TurnID != g.Children[0].ID || !strings.HasPrefix(g.Children[0].Final, payload.Answers[0].Answer) || payload.Answers[1].Excerpt || payload.Answers[1].Answer != g.Children[1].Final {
		t.Fatal("source attribution/excerpt mismatch")
	}
	// Exercise the same authenticated dispatch used by CLI and MCP.
	wire, _ := json.Marshal(map[string]any{"cwd": f.cwd, "command": "fanout", "action": "synthesize", "arguments": map[string]string{"id": g.ID, "target": "codex", "prompt": "Summarize both perspectives.", "key": "synthesis-1"}})
	req := httptest.NewRequest("POST", "http://localhost/_router/operate", bytes.NewReader(wire))
	req.Header.Set("Authorization", "Bearer fixture")
	rec := httptest.NewRecorder()
	f.s.ServeHTTP(rec, req)
	var receipt sessions.Response
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &receipt) != nil || receipt.Group == nil || receipt.Group.ID != newG.ID {
		t.Fatalf("managed dispatch %d %s", rec.Code, rec.Body)
	}
	same, e := f.s.synthesizeFanout(context.Background(), f.cwd, g.ID, "codex", "Summarize both perspectives.", "synthesis-1")
	if e != nil || same.Group.ID != newG.ID || len(f.d.inputs("codex")) != 2 {
		t.Fatal("duplicate synthesis", e)
	}
	if _, e = f.s.synthesizeFanout(context.Background(), f.cwd, g.ID, "codex", "Different instructions", "synthesis-1"); !errors.Is(e, sessions.ErrConflict) {
		t.Fatal(e)
	}
	other, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.synthesizeFanout(context.Background(), other, g.ID, "codex", "", ""); !errors.Is(e, sessions.ErrNotFound) {
		t.Fatal(e)
	}
	if _, e = f.s.synthesizeFanout(context.Background(), f.cwd, g.ID, "unconfigured", "Summarize", ""); !errors.Is(e, sessions.ErrInvalid) {
		t.Fatal(e)
	}
	before := f.finish(g.ID)
	if before.Status != g.Status || len(before.Children) != 3 || before.Children[0].Final != g.Children[0].Final {
		t.Fatal("original group was changed")
	}
	if text := nativeGroupText(g); len(text) > chatGroupLimit || !utf8.ValidString(text) || !strings.Contains(text, "fanout results "+g.ID) || !strings.Contains(text, g.Children[0].ID) || !strings.Contains(text, "no-peer · failed") {
		t.Fatal("chat projection omitted identities/results or exceeded bound")
	}
	marked := f.run([]string{"claude"}, "marked")
	if _, e = f.s.synthesizeFanout(context.Background(), f.cwd, marked.ID, "codex", "", "denied"); !errors.Is(e, sessions.ErrDenied) {
		t.Fatal("private suffix escaped policy", e)
	}
	nothing := f.run([]string{"missing"}, "unused")
	if _, e = f.s.synthesizeFanout(context.Background(), f.cwd, nothing.ID, "codex", "", "empty"); !errors.Is(e, sessions.ErrConflict) {
		t.Fatal(e)
	}
}

func TestSynthesisRespectReplayAvailabilityAndInstructionPolicy(t *testing.T) {
	f := newIntentFixture(t, nil, nil, true, nil)
	group := f.run([]string{"codex"}, "collect observations")
	if _, err := f.s.synthesizeFanout(context.Background(), f.cwd, group.ID, "codex", "@private do not send", "blocked"); !errors.Is(err, sessions.ErrDenied) {
		t.Fatal(err)
	}
	if _, err := f.s.synthesizeFanout(context.Background(), f.cwd, group.ID, "codex", strings.Repeat("s", sessions.MaxPromptBytes), "oversize"); !errors.Is(err, sessions.ErrInvalid) {
		t.Fatal(err)
	}
	f.m.Close()
	m, err := sessions.Open(f.s.Home, sessions.Options{Authorize: f.s.authorizeNative, Driver: f.d})
	if err != nil {
		t.Fatal(err)
	}
	f.s.managed.mu.Lock()
	f.s.managed.sessions = m
	f.s.managed.mu.Unlock()
	if _, err = f.s.synthesizeFanout(context.Background(), f.cwd, group.ID, "codex", "Summarize", "after-restart"); !errors.Is(err, sessions.ErrConflict) {
		t.Fatal("output was no longer retained", err)
	}
}

func TestTierFirstNativeExplicitPrivateAndOrdinaryTurns(t *testing.T) {
	var legacy atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { legacy.Add(1); w.WriteHeader(500) }))
	defer up.Close()
	f := newIntentFixture(t, []config.Model{voterModel(up, false)}, []config.Rule{{Name: "Private examples", Enabled: true, Harness: "codex", Keywords: []string{"private-example"}, Target: "private"}}, true, nil)
	cfg := *f.s.Config.Load()
	cfg.RoutingMode = "tier_first"
	id := cfg.Decision[0]
	voter := cfg.Models[id]
	voter.Protocol = "chat"
	voter.MaxContext = 4096
	cfg.Models = make(map[string]config.Model, len(f.s.Config.Load().Models))
	for id, m := range f.s.Config.Load().Models {
		cfg.Models[id] = m
	}
	cfg.Models[id] = voter
	raw, err := yaml.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f.s.Home, "config.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = f.s.Config.Reload(f.s.Home); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.send("direct", "Ask Codex to review this code.", "unverified-tier"); n != 412 {
		t.Fatalf("mode changed without verifying setup: %d", n)
	}
	if err = config.CompleteSetup(f.s.Home, "", config.Model{}, func(c *config.Config) error { return c.Validate() }); err != nil {
		t.Fatal(err)
	}
	if err = f.s.Config.Reload(f.s.Home); err != nil {
		t.Fatal(err)
	}
	if n, r := f.send("direct", "Ask Codex to review this code.", "tier"); n != 200 || r.Action != "local" || !strings.Contains(r.Text, "codex · completed") {
		t.Fatal(n, r)
	}
	if n, r := f.send("direct", "Ask Codex to review private-example.", "tier-private"); n != 200 || r.Action != "block" {
		t.Fatal(n, r)
	}
	if n, r := f.send("direct", "Use the best native harness to review code.", "tier-auto"); n != 200 || r.Action != "block" || !strings.Contains(r.Text, "Name the native harness") {
		t.Fatal(n, r)
	}
	if n, r := f.send("direct", "Use a map to track counts.", "ordinary-tier"); n != 200 || r.Action != "provider" {
		t.Fatal(n, r)
	}
	if len(f.d.inputs("codex")) != 1 || legacy.Load() != 0 {
		t.Fatal("legacy classifier or duplicate native turn", legacy.Load(), f.d.inputs("codex"))
	}
}
