// Command reviewer speaks just enough native stdio to test a two-turn review.
// Its private state lives only in this process. Reopening a fresh conversation
// for the second turn cannot reconstruct the marker or the original finding.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type textPart struct{ Text string }
type permissions struct{ Filesystem map[string]string }
type params struct {
	ThreadID, SessionID, Cwd string
	Input, Prompt            []textPart
	Config                   struct{ Permissions map[string]permissions }
}
type request struct {
	ID           json.RawMessage
	Method, Type string
	RequestID    string `json:"request_id"`
	SessionID    string `json:"session_id"`
	Message      struct{ Content string }
	Params       params
}

type reviewer struct{ id, focus, marker string }

func (r *reviewer) answer(prompt string) string {
	parts := strings.Split(prompt, "\n")
	if len(parts) != 3 {
		os.Exit(2)
	}
	switch parts[0] {
	case "review":
		if r.marker != "" {
			os.Exit(3)
		}
		r.focus, r.marker = parts[1], parts[2]
		return r.focus + "@" + r.id
	case "critique":
		if r.marker == "" || parts[1] == parts[2] {
			os.Exit(4)
		}
		return fmt.Sprintf("%s\n%s checks %s\n%s checks %s", r.marker, r.focus, parts[1], r.focus, parts[2])
	}
	os.Exit(5)
	return ""
}

func main() {
	args := os.Args[1:]
	switch strings.Join(args, " ") {
	case "--version":
		fmt.Println("fixture 1.2.3")
		return
	case "--help":
		fmt.Println("--include-partial-messages --resume --permission-prompt")
		return
	case "auth status --json":
		fmt.Println(`{"loggedIn":true}`)
		return
	case "app-server --help":
		fmt.Println("app-server")
		return
	case "login status":
		fmt.Println("Logged in")
		return
	case "acp --help":
		fmt.Println("--login")
		return
	case "models":
		fmt.Println("fixture-model")
		return
	case "usage --json":
		fmt.Println("{}")
		return
	}
	if len(args) == 0 || os.Getenv("HARNESS_ROUTER_MANAGED_SESSION") == "" {
		os.Exit(6)
	}
	// Linux CI may lack user namespaces. As the bwrap test double we check
	// the workspace mount and speak ACP directly, never executing the command.
	if filepath.Base(os.Args[0]) == "bwrap" {
		i := slices.Index(args, "--")
		cwd, err := os.Getwd()
		if err != nil || i < 5 || len(args) < i+3 || !slices.Equal(args[i-5:i], []string{"--ro-bind", cwd, cwd, "--chdir", cwd}) {
			os.Exit(7)
		}
		args = args[i+2:]
	}
	r := reviewer{id: fmt.Sprintf("native-%d", os.Getpid())}
	switch args[0] {
	case "--print":
		i := slices.Index(args, "--session-id")
		if i < 0 || i+1 >= len(args) || !slices.Contains(args, "Read,Grep,Glob") {
			os.Exit(8)
		}
		r.id = args[i+1]
	case "app-server":
	case "acp":
		if !slices.Contains(args, "--sandbox") {
			os.Exit(9)
		}
	default:
		os.Exit(10)
	}
	in := json.NewDecoder(os.Stdin)
	for {
		var q request
		if err := in.Decode(&q); err == io.EOF {
			return
		} else if err != nil {
			os.Exit(11)
		}
		switch args[0] {
		case "--print":
			r.claude(q)
		case "app-server":
			r.codex(q)
		case "acp":
			r.antigravity(q)
		}
	}
}

func (r *reviewer) claude(q request) {
	switch q.Type {
	case "control_request":
		fmt.Printf(`{"type":"control_response","response":{"request_id":%q,"subtype":"success"}}`+"\n", q.RequestID)
	case "user":
		if q.SessionID != r.id {
			os.Exit(12)
		}
		fmt.Printf(`{"type":"system","subtype":"init","session_id":%q,"model":"fixture-claude"}`+"\n", r.id)
		usage := `{"input_tokens":2,"cache_creation_input_tokens":38574,"cache_read_input_tokens":4338,"output_tokens":1266}`
		if r.marker != "" {
			usage = `{"input_tokens":4,"cache_creation_input_tokens":4072,"cache_read_input_tokens":42569,"output_tokens":807}`
		}
		fmt.Printf(`{"usage":%s,"type":"result","subtype":"success","session_id":%q,"result":%q}`+"\n", usage, r.id, r.answer(q.Message.Content))
	default:
		os.Exit(13)
	}
}

func (r *reviewer) codex(q request) {
	switch q.Method {
	case "initialize", "config/read":
		fmt.Printf(`{"id":%s,"result":{"config":{}}}`+"\n", q.ID)
	case "initialized":
	case "thread/start":
		if q.Params.Config.Permissions["harness_router"].Filesystem[q.Params.Cwd] != "read" {
			os.Exit(14)
		}
		fmt.Printf(`{"id":%s,"result":{"thread":{"id":%q},"model":"fixture-codex"}}`+"\n", q.ID, r.id)
	case "turn/start":
		if q.Params.ThreadID != r.id || len(q.Params.Input) != 1 {
			os.Exit(15)
		}
		usage := `{"inputTokens":38000,"cachedInputTokens":1000,"outputTokens":202,"reasoningOutputTokens":52}`
		if r.marker != "" {
			usage = `{"inputTokens":78689,"cachedInputTokens":39000,"outputTokens":402,"reasoningOutputTokens":112}`
		}
		text := r.answer(q.Params.Input[0].Text)
		fmt.Printf(`{"id":%s,"result":{"turn":{"id":"turn-%s"}}}`+"\n", q.ID, q.ID)
		fmt.Printf(`{"method":"thread/tokenUsage/updated","params":{"threadId":%q,"turnId":"turn-%s","tokenUsage":{"total":%s}}}`+"\n", r.id, q.ID, usage)
		fmt.Printf(`{"method":"item/completed","params":{"threadId":%q,"turnId":"turn-%s","item":{"type":"agentMessage","text":%q}}}`+"\n", r.id, q.ID, text)
		fmt.Printf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":"turn-%s","status":"completed"}}}`+"\n", r.id, q.ID)
	default:
		os.Exit(16)
	}
}

func (r *reviewer) antigravity(q request) {
	switch q.Method {
	case "initialize":
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}`+"\n", q.ID)
	case "session/new":
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":%q,"models":{"currentModelId":"fixture-model","availableModels":[{"modelId":"fixture-model"}]}}}`+"\n", q.ID, r.id)
	case "session/prompt":
		if q.Params.SessionID != r.id || len(q.Params.Prompt) != 1 {
			os.Exit(17)
		}
		usage := `{"inputTokens":38225,"cachedReadTokens":0,"outputTokens":5237,"thoughtTokens":4199,"totalTokens":43462}`
		if r.marker != "" {
			usage = `{"inputTokens":83292,"cachedReadTokens":38226,"outputTokens":6732,"thoughtTokens":5308,"totalTokens":90024}`
		}
		text := r.answer(q.Params.Prompt[0].Text)
		fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`+"\n", r.id, text)
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":%s}}`+"\n", q.ID, usage)
	default:
		os.Exit(18)
	}
}
