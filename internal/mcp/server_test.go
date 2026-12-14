package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ops"
)

func stubExecutor() ops.Executor {
	return ops.ExecutorFunc(func(ctx context.Context, req ops.Request, out io.Writer) error {
		var fields struct{ Prompt string }
		_ = json.Unmarshal(req.Arguments, &fields)
		switch {
		case strings.HasPrefix(fields.Prompt, "hold-"):
			_ = os.WriteFile(filepath.Join(req.Cwd, fields.Prompt), nil, 0600)
			<-ctx.Done()
			return ctx.Err()
		case fields.Prompt == "bad stdout":
			_, _ = io.WriteString(out, "private raw output")
			return errors.New("private exception")
		case fields.Prompt == "conflict":
			_, _ = io.WriteString(out, `{"error":{"code":"conflict","message":"Refresh the revision."}}`)
			return errors.New("private exception")
		case fields.Prompt == "large":
			_, _ = io.CopyN(out, strings.NewReader(strings.Repeat("x", maxReply+1024)), maxReply+1024)
			return errors.New("too large")
		}
		return json.NewEncoder(out).Encode(object{
			"argv": []string{req.Group, req.Verb},
			"cwd":  req.Cwd,
			"args": json.RawMessage(req.Arguments),
		})
	})
}

type client struct {
	t     *testing.T
	input *io.PipeWriter
	read  *json.Decoder
	cwd   string
}

func fixture(t *testing.T) *client {
	t.Helper()
	return fixtureWithExecutor(t, stubExecutor())
}

func fixtureWithExecutor(t *testing.T, exec ops.Executor) *client {
	t.Helper()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rd, w := io.Pipe()
	out, wr := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { err := ServeWithExecutor(ctx, rd, wr, cwd, exec); wr.Close(); done <- err }()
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

func TestLegacySchemasAndFixedInProcessInvocations(t *testing.T) {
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
		dispatched := res["structuredContent"].(object)
		argv := dispatched["argv"].([]any)
		if len(argv) != 2 || argv[0] != tt.group || argv[1] != tt.verb || dispatched["cwd"] != c.cwd {
			t.Fatal(dispatched)
		}
		want, _ := json.Marshal(tt.args)
		got, _ := json.Marshal(dispatched["args"])
		if !bytes.Equal(got, want) {
			t.Fatalf("args %s != %s", got, want)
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

func TestUnknownFieldsAndErrorRedaction(t *testing.T) {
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
			t.Fatal("lost structured operation errors")
		}
	}
	c.send("?", "tools/call", object{"name": "sh", "arguments": object{}})
	if c.response()["error"].(object)["code"] != float64(-32602) {
		t.Fatal("allowed arbitrary command")
	}
}

func TestCancelConcurrentCallsAndRejectReplacedCWD(t *testing.T) {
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
				t.Fatal("in-process handler did not start")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r := c.call("busy", "get_rules", object{})
	if r["isError"] != true {
		t.Fatal("unbounded concurrent calls", r)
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
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	rd, wr := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := server{ctx: ctx, stop: cancel, exec: stubExecutor(), cwd: launchDir{path: dir, identity: identity}, out: json.NewEncoder(wr), calls: map[string]context.CancelFunc{}}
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
	t.Fatal("in-process handlers did not finish")
}

func TestServeValidationErrors(t *testing.T) {
	if err := Serve(context.Background(), strings.NewReader(""), io.Discard, "relative", "/tmp"); err == nil {
		t.Fatal("accepted relative executable")
	}
	if err := ServeWithExecutor(context.Background(), strings.NewReader(""), io.Discard, "relative", stubExecutor()); err == nil {
		t.Fatal("accepted relative cwd")
	}
	if err := ServeWithExecutor(context.Background(), strings.NewReader(""), io.Discard, t.TempDir(), nil); err == nil {
		t.Fatal("accepted nil executor")
	}
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ServeWithExecutor(context.Background(), strings.NewReader(""), io.Discard, f, stubExecutor()); err == nil {
		t.Fatal("accepted file as launch directory")
	}
}

func TestInProcessMCPAndCLIParity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_ROUTER_HOME", home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := fixtureWithExecutor(t, ops.NewDispatcher(home, exe))
	c.legacy()

	// 1. Unconfigured rules/config parity (rule_schema, get_rules, setup_required on apply_rules).
	mcpSchema := c.call(10, "rule_schema", object{})
	if mcpSchema["isError"] != false {
		t.Fatalf("rule_schema failed: %v", mcpSchema)
	}
	var cliSchemaBuf bytes.Buffer
	if err := ops.RunRules(context.Background(), home, c.cwd, "schema", strings.NewReader("{}"), &cliSchemaBuf); err != nil {
		t.Fatal(err)
	}
	var cliSchema object
	if err := json.Unmarshal(cliSchemaBuf.Bytes(), &cliSchema); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mcpSchema["structuredContent"], cliSchema) {
		t.Fatalf("rule_schema MCP vs CLI mismatch")
	}

	mcpUnconfErr := c.call(11, "apply_rules", object{"revision": config.UnconfiguredRevision, "rules": []any{}})
	if mcpUnconfErr["isError"] != true {
		t.Fatalf("expected setup_required error, got: %v", mcpUnconfErr)
	}
	var cliErrBuf bytes.Buffer
	_ = ops.WriteConfigError(&cliErrBuf, ops.RunRules(context.Background(), home, c.cwd, "apply", strings.NewReader(`{"revision":"unconfigured","rules":[]}`), &cliErrBuf))
	var cliErrObj object
	if err := json.Unmarshal(cliErrBuf.Bytes(), &cliErrObj); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mcpUnconfErr["structuredContent"], cliErrObj) {
		t.Fatalf("setup_required error parity mismatch: mcp=%v cli=%v", mcpUnconfErr["structuredContent"], cliErrObj)
	}

	// 2. Configure router home and verify full config, rules, and harness parity in-process.
	const cfgYAML = `routing_mode: tier_first
models:
  writer: {model: local-writer, protocol: ollama, url: "http://127.0.0.1:1", local: true, max_context: 2048}
decision_models: [writer]
tiers: {default: [writer], private: [writer]}
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.CompleteSetup(home, "", config.Model{}, func(*config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}

	// get_config parity (workspace scope)
	mcpCfg := c.call(12, "get_config", object{"scope": "workspace"})
	if mcpCfg["isError"] != false {
		t.Fatalf("get_config failed: %v", mcpCfg)
	}
	var cliCfgBuf bytes.Buffer
	if err := ops.RunConfig(context.Background(), home, c.cwd, "get", strings.NewReader(`{"scope":"workspace"}`), &cliCfgBuf); err != nil {
		t.Fatal(err)
	}
	var cliCfg object
	if err := json.Unmarshal(cliCfgBuf.Bytes(), &cliCfg); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mcpCfg["structuredContent"], cliCfg) {
		t.Fatalf("get_config parity mismatch:\nmcp=%v\ncli=%v", mcpCfg["structuredContent"], cliCfg)
	}

	rev := mcpCfg["structuredContent"].(object)["revision"].(string)

	// preview_rules parity
	ruleDraft := object{
		"scope":    "workspace",
		"revision": rev,
		"rules": []any{
			object{"name": "Draft", "enabled": true, "workspace": ".", "keywords": []string{"draft"}, "target": "writer"},
		},
		"prompt":  "please DRAFT this",
		"harness": "codex",
	}
	mcpPreview := c.call(13, "preview_rules", ruleDraft)
	if mcpPreview["isError"] != false {
		t.Fatalf("preview_rules failed: %v", mcpPreview)
	}
	draftJSON, _ := json.Marshal(ruleDraft)
	var cliPreviewBuf bytes.Buffer
	if err := ops.RunRules(context.Background(), home, c.cwd, "preview", bytes.NewReader(draftJSON), &cliPreviewBuf); err != nil {
		t.Fatal(err)
	}
	var cliPreview object
	if err := json.Unmarshal(cliPreviewBuf.Bytes(), &cliPreview); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mcpPreview["structuredContent"], cliPreview) {
		t.Fatalf("preview_rules parity mismatch")
	}

	// apply_rules -> revision_conflict -> reset_rules via MCP in-process
	applyArgs := object{
		"scope":    "workspace",
		"revision": rev,
		"rules": []any{
			object{"name": "Draft", "enabled": true, "workspace": ".", "keywords": []string{"draft"}, "target": "writer"},
		},
	}
	mcpApplied := c.call(14, "apply_rules", applyArgs)
	if mcpApplied["isError"] != false {
		t.Fatalf("apply_rules failed: %v", mcpApplied)
	}
	newRev := mcpApplied["structuredContent"].(object)["revision"].(string)
	if newRev == rev {
		t.Fatal("expected new revision after apply_rules")
	}
	mcpStale := c.call(15, "apply_rules", applyArgs)
	if mcpStale["isError"] != true {
		t.Fatalf("expected revision conflict: %v", mcpStale)
	}
	if mcpStale["structuredContent"].(object)["error"].(object)["code"] != "revision_conflict" {
		t.Fatalf("unexpected conflict code: %v", mcpStale["structuredContent"])
	}
	mcpReset := c.call(16, "reset_rules", object{"scope": "workspace", "revision": newRev})
	if mcpReset["isError"] != false {
		t.Fatalf("reset_rules failed: %v", mcpReset)
	}

	// harness_profiles parity
	mcpProfiles := c.call(17, "harness_profiles", object{"scope": "workspace"})
	if mcpProfiles["isError"] != false {
		t.Fatalf("harness_profiles failed: %v", mcpProfiles)
	}
	var cliProfilesBuf bytes.Buffer
	if err := ops.RunOperation(context.Background(), ops.OperationRequest{
		Home:       home,
		Cwd:        c.cwd,
		Executable: exe,
		Group:      "harness",
		Action:     "profiles",
		Arguments:  json.RawMessage(`{"scope":"workspace"}`),
	}, &cliProfilesBuf); err != nil {
		t.Fatal(err)
	}
	var cliProfiles object
	if err := json.Unmarshal(cliProfilesBuf.Bytes(), &cliProfiles); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mcpProfiles["structuredContent"], cliProfiles) {
		t.Fatalf("harness_profiles parity mismatch")
	}
}
