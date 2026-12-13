package packaging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/harnesses"
	"github.com/ryanhelms/harness-router/internal/sessions"
	"github.com/ryanhelms/harness-router/internal/spi"
)

type reviewRig struct {
	cli, workspace string
	env            []string
	provider       spi.ExecTransportConfig
}

func (r *reviewRig) command(t *testing.T, input []byte, exe string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = r.workspace, r.env, bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", exe, args, err, stderr.String())
	}
	return out
}

func buildReviewBinaries(t *testing.T, root, bin string) string {
	t.Helper()
	// Keep the real daemon and health checks, but allocate an ephemeral
	// coordination port. Never discover or stop a developer's running router.
	source := filepath.Join(packageRoot(t), "internal", "service", "daemon.go")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	const addr = `const rendezvous = "127.0.0.1:47239"`
	if bytes.Count(data, []byte(addr)) != 1 {
		t.Fatal("cannot isolate daemon listener")
	}
	replacement := filepath.Join(root, "daemon.go")
	put(t, replacement, bytes.Replace(data, []byte(addr), []byte(`const rendezvous = "127.0.0.1:0"`), 1))
	type overlay struct{ Replace map[string]string }
	spec, err := json.Marshal(overlay{Replace: map[string]string{source: replacement}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "overlay.json")
	put(t, file, spec)
	build := exec.Command("go", "build", "-mod=readonly", "-overlay="+file, "-o", bin, "./cmd/harness-router", "./packaging/testdata/reviewer")
	build.Dir = packageRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build reviewer fixtures: %v: %s", err, output)
	}
	fixture := filepath.Join(bin, "reviewer")
	if runtime.GOOS == "linux" {
		if err := os.Link(fixture, filepath.Join(bin, "bwrap")); err != nil {
			t.Fatal(err)
		}
	}
	return fixture
}

func newReviewRig(t *testing.T) *reviewRig {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Antigravity workspace confinement requires macOS or Linux")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home, registry := filepath.Join(root, "bin"), filepath.Join(root, "router"), filepath.Join(root, "spi")
	r := &reviewRig{
		cli:       filepath.Join(bin, "harness-router"),
		workspace: filepath.Join(root, "workspace"),
		env: []string{
			"HOME=" + root, "PATH=" + bin, "TMPDIR=" + root,
			"HARNESS_ROUTER_HOME=" + home, "HARNESS_SPI_HOME=" + registry,
			"HARNESS_ROUTER_TOKEN=" + config.Random(),
		},
	}
	for _, dir := range []string{bin, home, r.workspace} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	fixture := buildReviewBinaries(t, root, bin)
	// Every profile has an absolute path, including the unused built-ins.
	// The child processes inherit neither user credentials nor host search paths.
	type profiles struct {
		Global map[string]harnesses.Profile `json:"global"`
	}
	absent := filepath.Join(bin, "absent")
	raw, err := json.Marshal(profiles{Global: map[string]harnesses.Profile{
		"claude":      {Kind: "claude", Executable: fixture},
		"codex":       {Kind: "codex", Executable: fixture},
		"gemini-neon": {Kind: "antigravity", Model: "fixture-model", Executable: fixture},
		"pi":          {Kind: "pi", Executable: absent},
		"copilot":     {Kind: "copilot", Executable: absent},
	}})
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(home, "harness-profiles.json"), raw)
	voter := config.Model{URL: "http://127.0.0.1:1", Model: "tev1:4b", Local: true, Protocol: "systemone"}
	if err := config.CompleteSetup(home, "fixture", voter, func(*config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	r.command(t, nil, r.cli, "spi-register")
	data, err := os.ReadFile(filepath.Join(registry, "contracts", spi.ContractAgentInvocation, "providers", "harness-router.json"))
	if err != nil {
		t.Fatal(err)
	}
	var desc spi.ProviderDescriptor
	if err := json.Unmarshal(data, &desc); err != nil {
		t.Fatal(err)
	}
	if desc.Exec == nil || desc.Exec.Command != r.cli || desc.Contract != spi.ContractAgentInvocation {
		t.Fatal("incorrect registration")
	}
	r.provider = *desc.Exec
	r.command(t, nil, r.cli, "start")
	t.Cleanup(func() { r.command(t, nil, r.cli, "stop") })
	return r
}

type reviewParams interface {
	spi.AgentInvocationInvokeTurnParams | spi.AgentInvocationListTargetsParams | spi.AgentInvocationListSessionsParams
}
type reviewResult interface {
	spi.AgentInvocationInvokeTurnResult | spi.AgentInvocationListTargetsResult | spi.AgentInvocationListSessionsResult
}

func reviewCall[Result reviewResult, Params reviewParams](t *testing.T, r *reviewRig, op string, p Params) spi.WireResponseEnvelope[Result] {
	t.Helper()
	req := spi.WireRequestEnvelope[Params]{
		SPI: spi.Version, Contract: spi.ContractAgentInvocation,
		Op: op, ID: config.Random(), Params: p,
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := r.command(t, append(b, '\n'), r.provider.Command, r.provider.Args...)
	var resp spi.WireResponseEnvelope[Result]
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid SPI reply %q: %v", raw, err)
	}
	if resp.ID != req.ID || resp.Provider != "harness-router" || resp.SPI != req.SPI || resp.ContractVersion != "0.1.0" {
		t.Fatalf("misattributed response: %+v", resp)
	}
	return resp
}

func (r *reviewRig) session(t *testing.T, id string) sessions.Session {
	t.Helper()
	raw := r.command(t, nil, r.cli, "session", "get", id, "--json")
	var resp sessions.Response
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Session == nil {
		t.Fatalf("session lookup: %s, %v", raw, err)
	}
	return *resp.Session
}

type reviewerCase struct {
	alias, target, model, focus, marker string
	finding                             string
	first, second                       sessions.Session
}

// TestThreeReviewerWorkflow uses a fresh SPI process for every call. Only
// the three long-lived native fixture processes can remember the first turn.
func TestThreeReviewerWorkflow(t *testing.T) {
	r := newReviewRig(t)
	reviewers := []reviewerCase{
		{alias: "claude-code", target: "claude", model: "fixture-claude", focus: "accessibility"},
		{alias: "codex", target: "codex", model: "fixture-codex", focus: "reliability"},
		{alias: "antigravity", target: "gemini-neon", model: "fixture-model", focus: "performance"},
	}
	listed := reviewCall[spi.AgentInvocationListTargetsResult](t, r, "list-targets", spi.AgentInvocationListTargetsParams{})
	if !listed.OK || listed.Result == nil {
		t.Fatalf("list-targets: %v", listed.Error)
	}
	for _, c := range reviewers {
		if !slices.ContainsFunc(listed.Result.Targets, func(target spi.AgentTargetInfo) bool { return target.ID == c.target && target.Status == "ready" }) {
			t.Fatalf("%s missing from ready targets: %+v", c.target, listed.Result.Targets)
		}
	}

	runRound := func(t *testing.T, phase string, action func(*testing.T, *reviewerCase)) {
		t.Helper()
		if !t.Run(phase, func(t *testing.T) {
			for i := range reviewers {
				t.Run(reviewers[i].target, func(t *testing.T) { t.Parallel(); action(t, &reviewers[i]) })
			}
		}) {
			t.FailNow()
		}
	}
	turn := func(t *testing.T, c *reviewerCase, prompt string, id *string) (sessions.Session, string) {
		t.Helper()
		resp := reviewCall[spi.AgentInvocationInvokeTurnResult](t, r, "invoke-turn", spi.AgentInvocationInvokeTurnParams{
			Target: &c.alias, SessionID: id, ReadOnly: true, Prompt: prompt, TimeoutMs: 20000,
		})
		got := resp.Result
		if !resp.OK || resp.Error != nil || got == nil || !got.OK || got.Target != c.target || got.Model != c.model || got.SessionID == "" || got.Truncated {
			t.Fatalf("turn: %+v, %v", got, resp.Error)
		}
		s := r.session(t, got.SessionID)
		if s.ID != got.SessionID || s.Target != c.target || s.Mode != "read-only" || s.NativeID == "" || s.TurnID == "" {
			t.Fatalf("wrong session: %+v", s)
		}
		return s, got.Output
	}
	runRound(t, "review", func(t *testing.T, c *reviewerCase) {
		c.marker = config.Random()
		c.first, c.finding = turn(t, c, "review\n"+c.focus+"\n"+c.marker, nil)
		if c.finding != c.focus+"@"+c.first.NativeID {
			t.Fatalf("unexpected public finding: %q", c.finding)
		}
	})
	// A session from another target must fail without advancing the session.
	wrong := reviewCall[spi.AgentInvocationInvokeTurnResult](t, r, "invoke-turn", spi.AgentInvocationInvokeTurnParams{
		Target: &reviewers[1].alias, SessionID: &reviewers[0].first.ID, ReadOnly: true, Prompt: "mismatch",
	})
	if wrong.OK || wrong.Error == nil {
		t.Fatal("accepted swapped session")
	}
	for _, c := range reviewers {
		if r.session(t, c.first.ID).TurnID != c.first.TurnID {
			t.Fatal("mismatch dispatched a turn")
		}
	}
	runRound(t, "critique", func(t *testing.T, c *reviewerCase) {
		prompt, want := "critique", c.marker
		for i := range reviewers {
			peer := &reviewers[i]
			if peer != c {
				prompt += "\n" + peer.finding
				want += "\n" + c.focus + " checks " + peer.finding
			}
		}
		var output string
		c.second, output = turn(t, c, prompt, &c.first.ID)
		if c.first.ID != c.second.ID || c.first.NativeID != c.second.NativeID {
			t.Fatalf("session changed for %s: %s/%s -> %s/%s", c.target, c.first.ID, c.first.NativeID, c.second.ID, c.second.NativeID)
		}
		if output != want {
			t.Fatalf("lost or mixed private history for %s: got %q, want %q", c.target, output, want)
		}
	})
	verifyReviewerUsage(t, r, reviewers)
	var ids, natives, turns []string
	for _, c := range reviewers {
		ids = append(ids, c.first.ID)
		natives = append(natives, c.first.NativeID)
		turns = append(turns, c.first.TurnID, c.second.TurnID)
	}
	for _, values := range [][]string{ids, natives, turns} {
		slices.Sort(values)
		if len(slices.Compact(values)) != len(values) {
			t.Fatalf("identity reused: %v", values)
		}
	}
	ledger := reviewCall[spi.AgentInvocationListSessionsResult](t, r, "list-sessions", spi.AgentInvocationListSessionsParams{})
	if !ledger.OK || ledger.Result == nil || len(ledger.Result.Sessions) != len(reviewers) {
		t.Fatalf("unexpected session ledger: %+v %v", ledger.Result, ledger.Error)
	}
	for _, c := range reviewers {
		if !slices.ContainsFunc(ledger.Result.Sessions, func(s spi.AgentInvocationSessionInfo) bool { return s.SessionID == c.first.ID && s.Target == c.target }) {
			t.Fatalf("%s missing from session ledger", c.target)
		}
	}
	if entries, err := os.ReadDir(r.workspace); err != nil || len(entries) != 0 {
		t.Fatalf("workspace changed: %v %v", entries, err)
	}
}

// A negative expectation means this native protocol did not report a value.
// Codex's example split is synthetic, including its cache and reasoning data.
func verifyReviewerUsage(t *testing.T, r *reviewRig, reviewers []reviewerCase) {
	t.Helper()
	type counts struct{ input, output, read, write, thinking int64 }
	expected := map[string][2]counts{
		"claude":      {{42914, 1266, 4338, 38574, -1}, {46645, 807, 42569, 4072, -1}},
		"codex":       {{38000, 202, 1000, -1, 52}, {40689, 200, 38000, -1, 60}},
		"gemini-neon": {{38225, 5237, 0, -1, 4199}, {45067, 1495, 38226, -1, 1109}},
	}
	value := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	var input, output int64
	for _, c := range reviewers {
		for i, id := range []string{c.first.TurnID, c.second.TurnID} {
			raw := r.command(t, nil, r.cli, "session", "get", id, "--json")
			var resp sessions.Response
			if err := json.Unmarshal(raw, &resp); err != nil || resp.Turn == nil || resp.Turn.Usage == nil {
				t.Fatalf("%s turn %d missing usage: %v", c.target, i+1, err)
			}
			u := resp.Turn.Usage
			got := counts{value(u.InputTokens), value(u.OutputTokens), value(u.CacheReadTokens), value(u.CacheWriteTokens), value(u.ThinkingTokens)}
			if want := expected[c.target][i]; got != want {
				t.Errorf("%s turn %d got %+v want %+v", c.target, i+1, got, want)
			}
			input += got.input
			output += got.output
		}
	}
	if input != 251540 || output != 9207 || input+output != 260747 {
		t.Fatalf("six turns: input %d output %d total %d", input, output, input+output)
	}
}
