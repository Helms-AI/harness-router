package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/operation"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Re-exec this test binary as a minimal CLI. It sees the actual argv,
// working directory and stdin from the stdio adapter on every platform.
func TestMain(m *testing.M) {
	if os.Getenv("HARNESS_MCP_TEST_HELPER") == "1" && len(os.Args) == 3 && (os.Args[1] == "rules" || os.Args[1] == "config" || operation.Known(os.Args[1], os.Args[2])) {
		raw, _ := io.ReadAll(os.Stdin)
		var fields struct{ Prompt string }
		_ = json.Unmarshal(raw, &fields)
		cwd, _ := os.Getwd()
		switch {
		case strings.HasPrefix(fields.Prompt, "hold-"):
			_ = os.WriteFile(filepath.Join(cwd, fields.Prompt), nil, 0600)
			time.Sleep(20 * time.Second)
		case fields.Prompt == "bad stdout":
			fmt.Fprint(os.Stdout, "private raw output")
			fmt.Fprint(os.Stderr, "private exception")
			os.Exit(1)
		case fields.Prompt == "conflict":
			fmt.Fprint(os.Stdout, `{"error":{"code":"conflict","message":"Refresh the revision."}}`)
			fmt.Fprint(os.Stderr, "private exception")
			os.Exit(1)
		case fields.Prompt == "large":
			_, _ = io.CopyN(os.Stdout, strings.NewReader(strings.Repeat("x", maxReply+1024)), maxReply+1024)
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(object{"argv": os.Args[1:], "cwd": cwd, "args": json.RawMessage(raw)})
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type client struct {
	t     *testing.T
	input *io.PipeWriter
	read  *json.Decoder
	cwd   string
}

func fixture(t *testing.T) *client {
	t.Helper()
	t.Setenv("HARNESS_MCP_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rd, w := io.Pipe()
	out, wr := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { err := Serve(ctx, rd, wr, exe, cwd); wr.Close(); done <- err }()
	t.Cleanup(func() {
		cancel()
		w.Close()
		out.Close()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("stdio server failed to stop")
		}
	})
	return &client{t: t, input: w, read: json.NewDecoder(out), cwd: cwd}
}

func (c *client) send(id any, method string, params object) {
	c.t.Helper()
	q := object{"jsonrpc": "2.0", "method": method, "params": params}
	if id != nil {
		q["id"] = id
	}
	if err := json.NewEncoder(c.input).Encode(q); err != nil {
		c.t.Fatal(err)
	}
}
func (c *client) response() object {
	c.t.Helper()
	var result object
	if err := c.read.Decode(&result); err != nil {
		c.t.Fatal(err)
	}
	return result
}
func (c *client) legacy() {
	c.t.Helper()
	c.send(1, "initialize", object{"protocolVersion": handshakeVersion})
	if c.response()["result"].(object)["protocolVersion"] != handshakeVersion {
		c.t.Fatal("negotiation")
	}
	c.send(nil, "notifications/initialized", object{})
}
func (c *client) call(id any, name string, args any) object {
	c.t.Helper()
	c.send(id, "tools/call", object{"name": name, "arguments": args})
	res := c.response()
	if res["error"] != nil {
		c.t.Fatal(res)
	}
	return res["result"].(object)
}

func TestLegacySchemasAndFixedCLIInvocations(t *testing.T) {
	c := fixture(t)
	c.legacy()
	c.send(2, "tools/list", object{})
	list := c.response()["result"].(object)["tools"].([]any)
	if len(list) != 10+len(operationTools()) {
		t.Fatal(list)
	}
	rev := strings.Repeat("a", 64)
	tests := []struct {
		name, group, verb string
		args              object
	}{
		{"get_config", "config", "get", object{"scope": "workspace"}},
		{"preview_changes", "config", "preview", object{"revision": rev, "work_types": []any{}}},
		{"apply_changes", "config", "apply", object{"revision": rev, "reset_work_types": true}},
		{"try_prompt", "config", "try", object{"prompt": "text containing '$HOME' and shell punctuation ; $(test)"}},
		{"verify_decision_model", "config", "verify", object{"revision": rev, "decision_policy": object{"decision_models": []any{object{"provider": "saved", "id": "local"}}, "min_confidence": 0.65, "decision_timeout_ms": 2500}}},
		{"get_rules", "rules", "get", object{}}, {"rule_schema", "rules", "schema", object{}},
		{"preview_rules", "rules", "preview", object{"revision": rev, "rules": []any{}, "prompt": "test"}},
		{"apply_rules", "rules", "apply", object{"revision": rev, "rules": []any{object{"name": "one", "enabled": true, "keywords": []string{"hello"}, "target": "local"}}}},
		{"reset_rules", "rules", "reset", object{"scope": "workspace", "revision": rev}},
	}
	for _, op := range operationTools() {
		args := object{}
		for _, field := range []string{"room", "target", "id", "key", "scope", "profile", "revision", "prompt", "targets", "allow", "approval", "controller"} {
			var required bool
			keys, _ := op.schema["required"].([]string)
			for _, key := range keys {
				if key == field {
					required = true
				}
			}
			if !required {
				continue
			}
			switch field {
			case "targets":
				args[field] = []string{"codex", "claude"}
			case "profile":
				args[field] = object{"kind": "codex"}
			case "scope":
				args[field] = "workspace"
			case "allow":
				args[field] = true
			default:
				args[field] = "fixture"
			}
		}
		tests = append(tests, struct {
			name, group, verb string
			args              object
		}{op.name, op.group, op.verb, args})
	}
	for i, tt := range tests {
		def := list[i].(object)
		schema := def["inputSchema"].(object)
		if def["name"] != tt.name || schema["type"] != "object" || schema["additionalProperties"] != false || schema["oneOf"] != nil {
			t.Fatal(def)
		}
		res := c.call(i+3, tt.name, tt.args)
		if res["isError"] != false {
			t.Fatal(res)
		}
		cli := res["structuredContent"].(object)
		argv := cli["argv"].([]any)
		if len(argv) != 2 || argv[0] != tt.group || argv[1] != tt.verb || cli["cwd"] != c.cwd {
			t.Fatal(cli)
		}
		want, _ := json.Marshal(tt.args)
		got, _ := json.Marshal(cli["args"])
		if !bytes.Equal(got, want) {
			t.Fatalf("stdin %s != %s", got, want)
		}
	}
}

func TestModernDiscoveryAndUnsupportedVersion(t *testing.T) {
	c := fixture(t)
	meta := object{"io.modelcontextprotocol/protocolVersion": modernVersion, "io.modelcontextprotocol/clientCapabilities": object{}}
	c.send("D", "server/discover", object{"_meta": meta})
	r := c.response()["result"].(object)
	if r["resultType"] != "complete" || r["supportedVersions"].([]any)[0] != modernVersion || r["_meta"].(object)["io.modelcontextprotocol/serverInfo"] == nil {
		t.Fatal(r)
	}
	c.send("C", "tools/call", object{"_meta": meta, "name": "get_rules", "arguments": object{}})
	if r = c.response()["result"].(object); r["isError"] != false || r["resultType"] != "complete" {
		t.Fatal(r)
	}
	meta["io.modelcontextprotocol/protocolVersion"] = "9999-01-01"
	c.send("V", "tools/list", object{"_meta": meta})
	if r = c.response()["error"].(object); r["code"] != float64(-32022) {
		t.Fatal(r)
	}
}

func TestUnknownFieldsAndCLIErrorRedaction(t *testing.T) {
	c := fixture(t)
	c.legacy()
	for _, tt := range []struct {
		name string
		in   object
	}{
		{"get_config", object{"cwd": "/another/workspace"}}, {"get_config", object{"Scope": "global"}},
		{"try_prompt", object{"arguments": []any{"--exec", "other"}}}, {"get_rules", object{"env": "HOME"}},
		{"verify_decision_model", object{"revision": "a", "decision_policy": object{"decision_models": []any{object{"provider": "subq", "api_key": "secret sentinel"}}, "min_confidence": 0.6, "decision_timeout_ms": 12}}},
		{"apply_rules", object{"revision": "a", "rules": []any{object{"name": "private", "enabled": true, "target": "local", "file": "/etc/hosts"}}}},
	} {
		r := c.call(tt.name, tt.name, tt.in)
		if r["isError"] != true || r["structuredContent"] != nil {
			t.Fatal(r)
		}
	}
	r := c.call("duplicate", "get_config", json.RawMessage(`{"scope":"global","scope":"workspace"}`))
	if r["isError"] != true || r["structuredContent"] != nil {
		t.Fatal("accepted duplicate field", r)
	}
	for _, p := range []string{"bad stdout", "large", "conflict"} {
		r := c.call("E", "try_prompt", object{"prompt": p})
		encoded, _ := json.Marshal(r)
		if r["isError"] != true || strings.Contains(string(encoded), "private") {
			t.Fatal(string(encoded))
		}
		if p == "conflict" && !strings.Contains(string(encoded), "Refresh the revision") {
			t.Fatal("lost structured CLI errors")
		}
	}
	c.send("?", "tools/call", object{"name": "sh", "arguments": object{}})
	if c.response()["error"].(object)["code"] != float64(-32602) {
		t.Fatal("allowed arbitrary command")
	}
}

func TestCancelConcurrentSubprocessesAndRejectReplacedCWD(t *testing.T) {
	c := fixture(t)
	c.legacy()
	for i := 0; i < maxCalls; i++ {
		id := fmt.Sprintf("hold-%d", i)
		c.send(id, "tools/call", object{"name": "try_prompt", "arguments": object{"prompt": id}})
	}
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; i < maxCalls; i++ {
		for {
			_, err := os.Stat(filepath.Join(c.cwd, fmt.Sprintf("hold-%d", i)))
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("subprocess did not start")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r := c.call("busy", "get_rules", object{})
	if r["isError"] != true {
		t.Fatal("unbounded subprocesses", r)
	}
	for i := 0; i < maxCalls; i++ {
		c.send(nil, "notifications/cancelled", object{"requestId": fmt.Sprintf("hold-%d", i)})
	}
	for i := 0; i < maxCalls; i++ {
		res := c.response()
		r = res["result"].(object)
		if r["isError"] != true || r["structuredContent"] != nil {
			t.Fatal(res)
		}
	}
	if err := os.Rename(c.cwd, c.cwd+"-moved"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(c.cwd + "-moved") })
	if err := os.Mkdir(c.cwd, 0700); err != nil {
		t.Fatal(err)
	}
	r = c.call("changed", "get_config", object{})
	if r["isError"] != true || r["structuredContent"] != nil {
		t.Fatal("changed workspace was followed", r)
	}
}

func TestFramingAndCancellationWhileReading(t *testing.T) {
	t.Setenv("HARNESS_MCP_TEST_HELPER", "1")
	exe, _ := os.Executable()
	body := strings.Repeat("x", maxFrame+100) + "\n" + `{"jsonrpc":"2.0","id":9,"method":"ping"}` + "\n"
	var out bytes.Buffer
	if err := Serve(context.Background(), strings.NewReader(body), &out, exe, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "-32600") || !strings.Contains(out.String(), `"id":9`) {
		t.Fatal(out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	rd, wr := io.Pipe()
	defer wr.Close()
	done := make(chan error, 1)
	cwd := t.TempDir()
	go func() { done <- Serve(ctx, rd, io.Discard, exe, cwd) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt stdin")
	}
}

func TestSlowConsumerBoundsPendingReplies(t *testing.T) {
	t.Setenv("HARNESS_MCP_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	rd, wr := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := server{ctx: ctx, stop: cancel, exe: exe, cwd: launchDir{path: dir, identity: identity}, out: json.NewEncoder(wr), calls: map[string]context.CancelFunc{}}
	defer func() { rd.Close(); wr.Close(); s.wg.Wait() }()
	tool := catalog()[0]
	for i := 0; i < maxCalls; i++ {
		id := fmt.Sprint(i)
		s.start(id, json.RawMessage(id), &tool, nil, handshakeVersion)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		active, pending := len(s.calls), s.pending
		s.mu.Unlock()
		if active == 0 {
			if pending != maxCalls {
				t.Fatalf("slow reader retained %d of %d results in its budget", pending, maxCalls)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("CLI subprocesses did not finish")
}
