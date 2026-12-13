package sessions

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The subprocess exercises the real stdin/stdout process lifecycle on every
// platform. Normal go test arguments always begin with a testing flag.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && slices.Contains([]string{"app-server", "--print", "acp"}, os.Args[1]) {
		os.Exit(serveWireFixture(os.Args[1]))
	}
	os.Exit(m.Run())
}

func serveWireFixture(kind string) int {
	in := bufio.NewReader(os.Stdin)
	dec := json.NewDecoder(in)
	dec.UseNumber()
	enc := json.NewEncoder(os.Stdout)
	write := func(v object) {
		if enc.Encode(v) != nil {
			os.Exit(3)
		}
	}
	read := func() object {
		var v object
		if dec.Decode(&v) != nil {
			os.Exit(0)
		}
		return v
	}
	if os.Getenv("OPENAI_API_KEY") != "" || os.Getenv("HARNESS_ROUTER_TOKEN") != "" {
		return 4
	}
	if os.Getenv("HARNESS_ROUTER_MANAGED_SESSION") == "fixture-managed" {
		cwd, err := os.Getwd()
		if err != nil || os.Getenv("HARNESS_ROUTER_HOME") != cwd || os.Getenv("HARNESS_ROUTER_DISPATCH") != "fixture-ticket" {
			return 10
		}
	}
	id := "fixture-native"
	for i, arg := range os.Args {
		if (arg == "--session-id" || arg == "--resume") && i+1 < len(os.Args) {
			id = os.Args[i+1]
		}
	}
	for {
		v := read()
		method := str(v, "method")
		params := obj(v, "params")
		reply := func(result object) { write(object{"id": v["id"], "result": result}) }
		switch kind {
		case "app-server":
			switch method {
			case "initialize":
				reply(object{"serverInfo": object{"name": "fixture"}})
			case "initialized":
			case "config/read":
				reply(object{"config": object{"mcp_servers": object{"existing": object{}}}})
			case "thread/start", "thread/resume":
				if at(params, "config", "mcp_servers", "existing", "enabled") != false {
					return 5
				}
				if method == "thread/resume" {
					id = str(params, "threadId")
					if id == "mismatch" {
						id = "other"
					}
				}
				reply(object{"thread": object{"id": id}, "model": "codex-model"})
			case "turn/start":
				tid := "fixture-turn"
				reply(object{"turn": object{"id": tid}})
				write(object{"method": "item/agentMessage/delta", "params": object{"threadId": id, "turnId": tid, "delta": "hello"}})
				write(object{"method": "item/commandExecution/requestApproval", "id": "restricted", "params": object{"threadId": id, "turnId": tid}})
				res := read()
				if str(res, "result", "decision") != "decline" {
					return 6
				}
				write(object{"method": "item/completed", "params": object{"threadId": id, "turnId": tid, "item": object{"type": "agentMessage", "text": "hello"}}})
				write(object{"method": "thread/tokenUsage/updated", "params": object{"threadId": id, "turnId": tid, "tokenUsage": object{"total": object{"inputTokens": 17, "outputTokens": 5}}}})
				write(object{"method": "turn/completed", "params": object{"threadId": id, "turn": object{"id": tid, "status": "completed"}}})
			}
		case "--print":
			switch str(v, "type") {
			case "control_request":
				write(object{"type": "control_response", "response": object{"subtype": "success", "request_id": str(v, "request_id"), "response": object{}}})
			case "user":
				if str(v, "session_id") != id {
					return 7
				}
				if id == "mismatch" {
					write(object{"type": "result", "subtype": "success", "result": "unattributed"})
					continue
				}
				write(object{"type": "system", "subtype": "init", "session_id": id, "model": "claude-model"})
				write(object{"type": "control_request", "request_id": "permission", "request": object{"subtype": "can_use_tool", "tool_name": "Read", "input": object{"file_path": "README.md"}}})
				res := read()
				if str(res, "response", "response", "behavior") != "allow" {
					return 8
				}
				write(object{"type": "stream_event", "event": object{"type": "content_block_delta", "delta": object{"type": "text_delta", "text": "hello"}}})
				write(object{"type": "result", "subtype": "success", "session_id": id, "result": "hello", "usage": object{"input_tokens": 12, "output_tokens": 3}})
			}
		case "acp":
			opts := func(current string) []object {
				return []object{{"id": "model", "category": "model", "currentValue": current, "options": []object{{"value": "gemini-4-neon-medium", "name": "Neon medium"}, {"value": "other", "name": "Default"}}}}
			}
			switch method {
			case "initialize":
				reply(object{"protocolVersion": 1, "agentCapabilities": object{"loadSession": true}})
			case "session/new", "session/load":
				out := object{"configOptions": opts("other")}
				if method == "session/new" {
					out["sessionId"] = id
				} else {
					id = str(params, "sessionId")
					if id == "mismatch" {
						out["sessionId"] = "other"
					}
				}
				reply(out)
			case "session/set_config_option":
				reply(object{"configOptions": opts(str(params, "value"))})
			case "session/prompt":
				write(object{"jsonrpc": "2.0", "method": "session/request_permission", "id": "p1", "params": object{"sessionId": id, "toolCall": object{"kind": "read", "title": "Read workspace file"}, "options": []object{{"kind": "allow_always", "optionId": "forever"}, {"kind": "allow_once", "optionId": "once"}}}})
				res := read()
				if str(res, "result", "outcome", "optionId") != "once" {
					return 9
				}
				write(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": id, "update": object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "hello"}}}})
				reply(object{"stopReason": "end_turn"})
			}
		}
	}
}

func TestNativeWireDrivers(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd := realDir(t)
	t.Setenv("OPENAI_API_KEY", "unshared-test-value")
	t.Setenv("HARNESS_ROUTER_TOKEN", "unshared-router-value")
	for _, kind := range []string{"codex", "claude", "antigravity"} {
		t.Run(kind, func(t *testing.T) {
			// The transport fixture itself has no user tools. OS containment is
			// exercised independently against the real ACP executable.
			spec := Spec{Target: Target{Kind: "fixture", Executable: exe}, Workspace: cwd, Directory: cwd, Mode: "read-only", RouterHome: cwd, SessionID: "fixture-managed", DispatchToken: "fixture-ticket"}
			var opener func(context.Context, Spec) (Conversation, error)
			switch kind {
			case "codex":
				opener = openCodex
			case "claude":
				opener = openClaude
			case "antigravity":
				opener = openAntigravity
				spec.Target.Model = "neon-medium" // display alias, not the selected model ID
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			conv, err := opener(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer conv.Close()
			if conv.ID() == "" {
				t.Fatal("missing native ID")
			}
			var delta strings.Builder
			asks := 0
			result, err := conv.Run(ctx, "hi", Hooks{Emit: func(k, v string) {
				if k == "delta" {
					delta.WriteString(v)
				}
			}, Approve: func(context.Context, string) bool { asks++; return true }})
			wantModel := map[string]string{"codex": "codex-model", "claude": "claude-model", "antigravity": "gemini-4-neon-medium"}[kind]
			if err != nil || result.Final != "hello" || delta.String() != "hello" || result.Model != wantModel {
				t.Fatal(result, delta.String(), err)
			}
			if kind != "codex" && asks != 1 {
				t.Fatalf("expected scoped permission, got %d", asks)
			}
			if kind == "codex" && (result.Usage == nil || *result.Usage.InputTokens != 17 || *result.Usage.OutputTokens != 5) {
				t.Fatal("missing per-turn Codex usage")
			}
			if kind == "claude" && (result.Usage == nil || *result.Usage.OutputTokens != 3) {
				t.Fatal("missing native usage")
			}
			spec.NativeID = conv.ID()
			conv.Close()
			resumed, err := opener(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			if resumed.ID() != spec.NativeID {
				t.Fatal("resume lost native ID")
			}
			hooks := Hooks{Emit: func(string, string) {}, Approve: func(context.Context, string) bool { return true }}
			next, err := resumed.Run(ctx, "second", hooks)
			if err != nil || next.Model != wantModel || next.Final != "hello" {
				t.Fatal(next, err)
			}
			resumed.Close()
			spec.NativeID = "mismatch"
			wrong, err := opener(ctx, spec)
			if err == nil {
				defer wrong.Close()
				_, err = wrong.Run(ctx, "unexpected", hooks)
			}
			if err == nil || !strings.Contains(err.Error(), "session") && !strings.Contains(err.Error(), "thread identity") {
				t.Fatalf("unconfirmed resume returned %v", err)
			}
		})
	}
}

func TestAntigravityUnavailableModelNeverSubstitutes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd := realDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := Spec{Target: Target{Kind: "fixture", Executable: exe, Model: "missing-model"}, Directory: cwd, Workspace: cwd, Mode: "read-only"}
	if conv, err := openAntigravity(ctx, s); err == nil {
		conv.Close()
		t.Fatal("accepted unentitled model")
	} else if !strings.Contains(fmt.Sprint(err), "unavailable") {
		t.Fatal(err)
	}
}
