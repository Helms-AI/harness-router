package ops

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const fixtureFan = "fan_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// busSourceEnv names an agent-bus plugin directory at the pinned version, for example a
// marketplace checkout's plugins/agent-bus. Tests that run the real CLI skip without it.
const busSourceEnv = "HARNESS_ROUTER_AGENT_BUS_SOURCE"

func busSource(t *testing.T) string {
	t.Helper()
	root, ok := optionalBusSource(t)
	if !ok {
		t.Skip("set " + busSourceEnv + " to an agent-bus " + BundledBusVersion + " plugin directory")
	}
	return root
}

func optionalBusSource(t *testing.T) (string, bool) {
	t.Helper()
	root := os.Getenv(busSourceEnv)
	if root == "" {
		return "", false
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return real, true
}

func fixtureFile(t *testing.T, file string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func testBusCLI(t *testing.T, node, root, cwd, agent string, args ...string) json.RawMessage {
	t.Helper()
	cmd := exec.Command(node, append([]string{filepath.Join(root, "scripts", "agent-bus"), "--json", "--agent", agent}, args...)...)
	cmd.Dir, cmd.Env = cwd, BusEnvironment(false)
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("fixture CLI failed: %v", err)
	}
	return data
}

func shareFixtureResult(ctx context.Context, action string, fields map[string]any) (json.RawMessage, error) {
	if action != "results" || len(fields) != 1 || fields["id"] != fixtureFan {
		panic("unexpected scope or action")
	}
	return json.RawMessage(`{"done":true,"group":{"id":"` + fixtureFan + `","status":"partial","children":[
		{"target":"codex","status":"completed","prompt":"private raw prompt","final":"private completion","model":"private model","artifacts":["/private/path"]},
		{"target":"claude","status":"failed","error":"sensitive trace","session_id":"private session"}]}}`), nil
}

func TestShareFanoutThroughVerifiedAgentBus(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js for the Agent Bus CLI")
	}
	root := busSource(t)
	dir := t.TempDir()
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	home, cwd := filepath.Join(dir, "router"), filepath.Join(dir, "workspace")
	if err = os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AGENT_BUS_AGENT", "")
	t.Setenv("AGENT_BUS_PROJECT_SCOPE", "exact")
	t.Setenv("AGENT_BUS_NO_PROJECT_CONFIG", "")
	t.Setenv("AGENT_BUS_CONFIG", filepath.Join(dir, "global.json"))
	t.Setenv("AGENT_BUS_ROOT", filepath.Join(dir, "bus"))
	fixtureFile(t, filepath.Join(home, "agent-bus-share.json"), BusBinding{PluginRoot: root, SHA256: BundledBusHash, Node: node})
	fixtureFile(t, filepath.Join(dir, "global.json"), map[string]any{"agent": "sender"})
	// A project can select local routing preferences but cannot supply the sender's identity.
	fixtureFile(t, filepath.Join(cwd, ".agent-bus.json"), map[string]any{"agent": "untrusted-project"})
	testBusCLI(t, node, root, cwd, "sender", "room", "create", "work-fanout", "--private")
	testBusCLI(t, node, root, cwd, "sender", "room", "invite", "work-fanout", "member")
	testBusCLI(t, node, root, cwd, "member", "room", "join", "work-fanout")
	input := json.RawMessage(`{"id":"` + fixtureFan + `","room":"work-fanout"}`)
	first, err := ShareFanout(context.Background(), home, cwd, input, shareFixtureResult)
	if err != nil || first.Status != "delivered" || first.ConfirmedRoutes != 1 {
		t.Fatalf("share %+v err %v", first, err)
	}
	again, err := ShareFanout(context.Background(), home, cwd, input, shareFixtureResult)
	if err != nil || first != again {
		t.Fatalf("retry %+v err %v", again, err)
	}
	got := testBusCLI(t, node, root, cwd, "member", "inbox", "--all", "--thread", fixtureFan)
	var messages []struct{ From, Room, Thread, Marker, Body, ID string }
	if err = json.Unmarshal(got, &messages); err != nil || len(messages) != 1 {
		t.Fatalf("expected one envelope, %v", err)
	}
	msg := messages[0]
	if msg.From != "sender" || msg.ID != first.EnvelopeID || msg.Room != first.Room || msg.Thread != fixtureFan || msg.Marker != "PROGRESS" ||
		msg.Body != "Fan-out partial.\nclaude failed\ncodex completed" {
		t.Fatalf("unexpected shared metadata: %+v", msg)
	}
	if strings.Contains(string(got), "private") || strings.Contains(string(got), "sensitive") {
		t.Fatal("unexpected private result fields shared")
	}
	t.Setenv("AGENT_BUS_AGENT", "outsider")
	if _, err = ShareFanout(context.Background(), home, cwd, input, shareFixtureResult); err == nil || !strings.Contains(err.Error(), "not_member") {
		t.Fatalf("room permissions were not enforced: %v", err)
	}
}

func TestShareValidatesDestinationBeforeReadingResults(t *testing.T) {
	for _, input := range []string{`{"id":"` + fixtureFan + `"}`, `{"id":"` + fixtureFan + `","room":"../a"}`, `{"id":"wrong","room":"a"}`,
		`{"id":"` + fixtureFan + `","room":"a","prompt":"extra"}`} {
		_, err := ShareFanout(context.Background(), t.TempDir(), t.TempDir(), json.RawMessage(input), func(context.Context, string, map[string]any) (json.RawMessage, error) {
			t.Fatal("looked up results before input validation")
			return nil, nil
		})
		if err == nil {
			t.Fatal("accepted invalid share", input)
		}
	}
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(`{"id":"` + fixtureFan + `","room":"work"}`)
	for _, data := range []string{`{"done":false,"group":{"id":"` + fixtureFan + `","status":"running"}}`,
		`{"done":true,"group":{"id":"fan_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","status":"complete"}}`,
		`{"done":true,"group":{"id":"` + fixtureFan + `","status":"complete","children":[{"target":"fake\nleak","status":"completed"}]}}`} {
		_, err = ShareFanout(context.Background(), d, d, input, func(context.Context, string, map[string]any) (json.RawMessage, error) {
			return json.RawMessage(data), nil
		})
		if err == nil {
			t.Fatal("accepted unfinished, cross-group, or invalid projection")
		}
	}
}

func TestBusPackagePinAndChildEnvironment(t *testing.T) {
	if root, ok := optionalBusSource(t); ok && verifiedBusFiles(root, BundledBusHash) == nil {
		t.Fatal("bundled Agent Bus pin differs from runtime code")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(dir, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, filepath.Join(dir, "scripts", "agent-bus"), "replaced entry")
	if verifiedBusFiles(dir, BundledBusHash) != nil {
		t.Fatal("accepted changed runtime code")
	}
	t.Setenv("NODE_OPTIONS", "--unsafe-test-value")
	t.Setenv("HARNESS_ROUTER_TOKEN", "test-router-private")
	t.Setenv("ANTHROPIC_API_KEY", "test-foreign-key")
	t.Setenv("SLACK_BOT_TOKEN", "test-agent-bus")
	t.Setenv("SLACK_APP_TOKEN", "test-socket")
	for _, allow := range []bool{false, true} {
		env := BusEnvironment(allow)
		for _, s := range env {
			if strings.HasPrefix(s, "NODE_") || strings.HasPrefix(s, "HARNESS_ROUTER_") || strings.HasPrefix(s, "ANTHROPIC_") ||
				strings.HasPrefix(s, "SLACK_APP_") {
				t.Fatal("leaked unneeded execution or provider environment")
			}
		}
		if slices.Contains(env, "SLACK_BOT_TOKEN=test-agent-bus") != allow {
			t.Fatal("Slack transport opt-in mismatch")
		}
	}
	name := "node"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	f := filepath.Join(dir, name)
	if err = os.WriteFile(f, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = busNode(f, dir); err == nil {
		t.Fatal("accepted workspace-supplied runtime")
	}
}

func TestBusUsesInstalledPackageOrExplicitGlobalBinding(t *testing.T) {
	root := busSource(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(home, "workspace")
	if err = os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js")
	}
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	if _, _, _, _, err = busRuntime(home, cwd); err == nil {
		t.Fatal("accepted missing Agent Bus")
	}
	cache := filepath.Join(os.Getenv("CODEX_HOME"), "plugins", "cache", "fixture-market", "agent-bus", BundledBusVersion)
	if err = os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(root, cache); err != nil {
		t.Skip("platform does not allow test directory symlinks")
	}
	resolved, entry, _, clean, err := busRuntime(home, cwd)
	if err != nil {
		t.Fatal(err)
	}
	defer clean()
	expected, _ := filepath.EvalSymlinks(node)
	if resolved != expected || strings.HasPrefix(entry, root) {
		t.Fatal("installation failed to stage verified bytes")
	}
	fixtureFile(t, filepath.Join(home, "agent-bus-share.json"), BusBinding{PluginRoot: root, SHA256: strings.Repeat("0", 64)})
	if _, _, _, _, err = busRuntime(home, cwd); err == nil {
		t.Fatal("explicit invalid pin fell back to a different installation")
	}
}
