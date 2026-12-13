package main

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
	"time"

	"github.com/Helms-AI/harness-router/internal/ingress"
)

func TestNativeCompletionProjectsOnlyTerminalTurnMetadata(t *testing.T) {
	cwd := t.TempDir()
	event := map[string]any{"hook_event_name": "Stop", "cwd": cwd, "session_id": "abc", "turn_id": "def", "model": "codex-model",
		"last_assistant_message": "private reply", "transcript_path": "private path", "tool_input": map[string]string{"token": "private credential"},
		"usage": map[string]int{"input_tokens": 999999}, "total_cost_usd": 100, "duration_ms": 123,
	}
	payload, _ := json.Marshal(event)
	n, ok := decodeNativeCompletion("codex", bytes.NewReader(payload))
	if !ok || n.Status != "completed" || n.Cwd != cwd || n.RequestID != "abc/def" || n.SessionID != "abc" || n.Model != "codex-model" || n.InputTokens != nil || n.OutputTokens != nil || n.ElapsedMS != nil || n.CostUSD != nil {
		t.Fatal(n, ok)
	}
	out, err := json.Marshal(n)
	if err != nil || bytes.Contains(out, []byte("private")) || bytes.Contains(out, []byte("999999")) {
		t.Fatal("more than the completion projection was retained")
	}
	delete(event, "turn_id")
	event["hook_event_name"] = "StopFailure"
	event["turn_duration_ms"] = 53
	event["turn_usage"] = map[string]int{"input_tokens": 0, "output_tokens": 8}
	event["turn_cost_usd"] = 0.25
	event["model"] = "malformed model or command"
	payload, _ = json.Marshal(event)
	n, ok = decodeNativeCompletion("claude-code", bytes.NewReader(payload))
	if !ok || n.Status != "failed" || n.RequestID != "" || n.SessionID != "abc" || n.Model != "" || n.InputTokens == nil || *n.InputTokens != 0 || n.OutputTokens == nil || *n.OutputTokens != 8 || n.ElapsedMS == nil || *n.ElapsedMS != 53 || n.CostUSD == nil || *n.CostUSD != 0.25 {
		t.Fatal(n, ok)
	}
	if _, ok = decodeNativeCompletion("codex", bytes.NewReader(payload)); ok {
		t.Fatal("Codex accepted a Claude-only event")
	}
	event["hook_event_name"] = "Interrupt"
	payload, _ = json.Marshal(event)
	n, ok = decodeNativeCompletion("codex", bytes.NewReader(payload))
	if !ok || n.Status != "interrupted" {
		t.Fatal(n, ok)
	}
	if _, ok = decodeNativeCompletion("claude-code", bytes.NewReader(payload)); ok {
		t.Fatal("Claude accepted a Codex-only event")
	}
	event["agent_id"] = "nested"
	payload, _ = json.Marshal(event)
	if _, ok = decodeNativeCompletion("codex", bytes.NewReader(payload)); ok {
		t.Fatal("subagent completion could be attributed to main turn")
	}
	delete(event, "agent_id")
	event["last_assistant_message"] = strings.Repeat("x", 2<<20)
	payload, _ = json.Marshal(event)
	if _, ok = decodeNativeCompletion("codex", bytes.NewReader(payload)); ok {
		t.Fatal("oversized host event accepted")
	}
}

func TestNativeCompletionNeverChangesHostOutcome(t *testing.T) {
	t.Setenv("HARNESS_ROUTER_MANAGED_SESSION", "owned-test")
	for _, event := range []string{`{"hook_event_name":"Stop","session_id":"test"}`, `{"private":`, `{"hook_event_name":"UserPromptSubmit","session_id":"test"}`} {
		var out bytes.Buffer
		if err := nativeComplete(context.Background(), t.TempDir(), []string{"--harness", "codex"}, strings.NewReader(event), &out); err != nil || strings.TrimSpace(out.String()) != "{}" {
			t.Fatal(out.String(), err)
		}
	}
}

// A real native CLI invokes this helper with its own hook payload. Only the
// same allowlisted projection used by the router leaves the helper.
func TestCaptureLiveClaudeHook(t *testing.T) {
	dest := os.Getenv("HARNESS_ROUTER_LIVE_STOP_CAPTURE")
	if dest == "" {
		t.Skip("issued by TestLiveClaudeStopProjection")
	}
	n, ok := decodeNativeCompletion("claude-code", os.Stdin)
	if !ok {
		os.Exit(4)
	}
	data, err := json.Marshal(n)
	if err != nil || os.WriteFile(dest, data, 0600) != nil {
		os.Exit(5)
	}
	os.Stdout.WriteString("{}\n")
	os.Exit(0)
}

func TestLiveClaudeStopProjection(t *testing.T) {
	if os.Getenv("HARNESS_ROUTER_LIVE_CLAUDE_STOP") != "1" || runtime.GOOS == "windows" {
		t.Skip("set HARNESS_ROUTER_LIVE_CLAUDE_STOP=1 to exercise an authenticated Claude Stop event")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "completion.json")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	command := quote(exe) + " -test.run='^TestCaptureLiveClaudeHook$'"
	hook := map[string]any{"type": "command", "command": command, "timeout": 4}
	settings, _ := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": []any{hook}}}}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude, "--print", "--restricted", "--setting-sources", "", "--strict-mcp-config", "--disable-slash-commands", "--settings", string(settings), "--tools", "", "--", "Respond with exactly NATIVE_STOP_OK. Use no tools.")
	cmd.Dir = cwd
	for _, k := range []string{"HOME", "USER", "LOGNAME", "PATH", "LANG", "LC_ALL", "TMPDIR", "CLAUDE_CONFIG_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "HARNESS_ROUTER_LIVE_STOP_CAPTURE="+dest)
	output, err := cmd.Output()
	if err != nil || !bytes.Contains(output, []byte("NATIVE_STOP_OK")) {
		t.Fatalf("native smoke prompt failed, marker=%t, err=%v", bytes.Contains(output, []byte("NATIVE_STOP_OK")), err)
	}
	payload, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("native Stop hook did not deliver its projected receipt: %v", err)
	}
	var n ingress.NativeCompletion
	if err = json.Unmarshal(payload, &n); err != nil || n.Status != "completed" || n.SessionID == "" || n.Cwd != cwd || bytes.Contains(payload, []byte("NATIVE_STOP_OK")) {
		t.Fatal("unexpected native completion metadata", err)
	}
	t.Logf("Authenticated Claude Stop supplied an exact workspace and native session. Per-turn model=%t, usage=%t", n.Model != "", n.InputTokens != nil || n.OutputTokens != nil)
}
