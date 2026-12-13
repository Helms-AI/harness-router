package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/service"
)

func TestNativeRunPreservesProviderAndRefusesUnsupported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX CLI fixture")
	}
	home := t.TempDir()
	executables := t.TempDir()
	fake := []byte("#!/bin/sh\nprintf '%s\\n' \"$HARNESS_ROUTER_WRAPPER_HOOK_ACTIVE\" \"$ANTHROPIC_MODEL\" \"$ANTHROPIC_BASE_URL\" \"$ANTHROPIC_API_KEY\" \"$@\"\n")
	for _, name := range []string{"claude", "pi", "copilot"} {
		if err := os.WriteFile(filepath.Join(executables, name), fake, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", executables)
	t.Setenv("ANTHROPIC_MODEL", "native-model")
	t.Setenv("ANTHROPIC_BASE_URL", "https://fixture.invalid")
	t.Setenv("ANTHROPIC_API_KEY", "caller-fixture")
	ensure := func(context.Context) (service.Runtime, error) {
		t.Fatal("native launch contacted the gateway")
		return service.Runtime{}, nil
	}
	for _, name := range []string{"claude-code", "pi"} {
		var out bytes.Buffer
		if err := Command(context.Background(), []string{"run", name, "--", "--model", "caller choice"}, home, ensure, &out); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 8 || lines[0] != "1" || lines[1] != "native-model" || lines[2] != "https://fixture.invalid" || lines[3] != "caller-fixture" || lines[6] != "--model" || lines[7] != "caller choice" {
			t.Fatalf("%s: %q", name, lines)
		}
		if name == "pi" && lines[4] != "--extension" || name == "claude-code" && (lines[4] != "--settings" || !strings.Contains(lines[5], "UserPromptSubmit")) {
			t.Fatalf("missing hook in %v", lines)
		}
	}
	for _, args := range [][]string{{"run", "copilot"}, {"print-env", "chat"}, {"run", "claude-code", "--", "--safe-mode"}} {
		var out bytes.Buffer
		if err := Command(context.Background(), args, home, ensure, &out); err == nil || out.Len() != 0 {
			t.Fatal(args, err, out.String())
		}
	}
}

func TestNativeAttachRefreshesOnlyOwnedWrapper(t *testing.T) {
	home, _ := rig(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	manifests, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	m := manifests["codex"]
	if err := attach(m, home, "/old/router", "http://localhost/"); err != nil {
		t.Fatal(err)
	}
	s, err := readState(home, m.Name)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	m.Strategy = "wrapper"
	if err := attach(m, home, "/new/router", ""); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(s.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("existing gateway sidecar changed", err)
	}
	body, err := os.ReadFile(s.Wrapper)
	if err != nil || !bytes.Contains(body, []byte("/new/router")) {
		t.Fatal("outdated executable", err)
	}
	// Reconcile an interrupted migration with the new launcher already present.
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(home, m.Name), b, 0600); err != nil {
		t.Fatal(err)
	}
	if err := attach(m, home, "/new/router", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Wrapper, []byte("owner's edit"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := attach(m, home, "/other/router", ""); err == nil {
		t.Fatal("overwrote edited wrapper")
	}
}

func TestCodexConflictingFlags(t *testing.T) {
	for _, args := range [][]string{{"--model", "gpt-example"}, {"-c", "model_reasoning_effort=high"}, {"--disable", "web_search"}, {"--", "hooks"}} {
		if codexHookConflict(args) {
			t.Fatal("unexpected conflict", args)
		}
	}
	for _, args := range [][]string{{"--config=hooks=[]"}, {"-c", "hooks.UserPromptSubmit=[]"}, {"--disable=hooks"}, {"--remote=ssh://example.invalid"}, {"-Canother-dir"}, {"-cfeatures.hooks=false"}} {
		if !codexHookConflict(args) {
			t.Fatal("missing conflict", args)
		}
	}
}

func TestCodexNativeTrustPreflight(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js fixture unavailable")
	}
	// A fixture implementing the native JSON-RPC handshake takes the place
	// of the user's real Codex profile in regular tests.
	script := filepath.Join(t.TempDir(), "preflight.cjs")
	const js = `
const rl=require("node:readline").createInterface({input:process.stdin});
rl.on("line", line=>{
 const m=JSON.parse(line);
 if(m.method==="initialize") console.log(JSON.stringify({id:m.id,result:{}}));
 if(m.method==="hooks/list") console.log(JSON.stringify({id:m.id,result:{data:[{errors:[],hooks:[{source:"sessionFlags",eventName:"userPromptSubmit",handlerType:"command",enabled:true,command:"exact command",trustStatus:process.env.FIXTURE_TRUST}]}]}}));
});
`
	if err := os.WriteFile(script, []byte(js), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status, command string
		ok              bool
	}{{"untrusted", "exact command", false}, {"trusted", "exact command", true}, {"trusted", "other", false}} {
		ok := trustedCodexHook(context.Background(), node, []string{script}, tc.command, append(os.Environ(), "FIXTURE_TRUST="+tc.status))
		if ok != tc.ok {
			t.Fatalf("trust status %s with command %q: %t", tc.status, tc.command, ok)
		}
	}
}
