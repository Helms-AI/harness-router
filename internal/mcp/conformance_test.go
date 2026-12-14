package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	bundle "github.com/Helms-AI/harness-router"
	"github.com/Helms-AI/harness-router/internal/operation"
	"github.com/Helms-AI/mcp-kit-go/audit"
	"github.com/Helms-AI/mcp-kit-go/guards"
)

type operationSpecDocument struct {
	SpecVersion string               `json:"specVersion"`
	Service     operationSpecService `json:"service"`
	Operations  []operationSpecItem  `json:"operations"`
}

type operationSpecService struct {
	Name        string `json:"name"`
	ToolPrefix  string `json:"toolPrefix"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
}

type operationSpecItem struct {
	ID           string              `json:"id"`
	CLI          operationSpecCLI    `json:"cli"`
	MCP          operationSpecMCP    `json:"mcp"`
	Policy       operationSpecPolicy `json:"policy"`
	InputSchema  map[string]any      `json:"inputSchema"`
	OutputSchema map[string]any      `json:"outputSchema"`
}

type operationSpecCLI struct {
	Path    []string `json:"path"`
	Summary string   `json:"summary,omitempty"`
}

type operationSpecMCP struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

type operationSpecPolicy struct {
	Access     string `json:"access"`
	Audit      bool   `json:"audit"`
	Idempotent bool   `json:"idempotent"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func buildRealBinary(t *testing.T) string {
	t.Helper()
	binName := "harness-router"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	cmd := exec.Command("go", "build", "-mod=readonly", "-o", binPath, "./cmd/harness-router")
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return binPath
}

func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	return out
}

func titleFromSnake(name string) string {
	parts := strings.Split(name, "_")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func accessPolicyFor(t tool) string {
	if !t.write {
		return "read"
	}
	switch t.name {
	case "reset_rules", "harness_cancel", "harness_reset_profile", "session_interrupt", "session_stop", "cancel_job":
		return "destructive"
	default:
		return "write"
	}
}

func buildExpectedOperationSpec(t *testing.T) operationSpecDocument {
	t.Helper()
	tools := catalog()
	ops := make([]operationSpecItem, 0, len(tools))
	for _, tl := range tools {
		schema, ok := normalizeJSON(t, tl.schema).(map[string]any)
		if !ok {
			t.Fatalf("schema for %s did not normalize to object", tl.name)
		}
		ops = append(ops, operationSpecItem{
			ID: tl.group + "." + tl.verb,
			CLI: operationSpecCLI{
				Path:    []string{tl.group, tl.verb},
				Summary: tl.description,
			},
			MCP: operationSpecMCP{
				Name:        tl.name,
				Title:       titleFromSnake(tl.name),
				Description: tl.description,
			},
			Policy: operationSpecPolicy{
				Access:     accessPolicyFor(tl),
				Audit:      tl.write,
				Idempotent: !tl.write,
			},
			InputSchema:  schema,
			OutputSchema: map[string]any{"type": "object"},
		})
	}
	return operationSpecDocument{
		SpecVersion: "1.0.0",
		Service: operationSpecService{
			Name:        "harness-router",
			ToolPrefix:  "harness_router",
			Version:     bundle.PackageVersion(),
			Description: "Route models by workspace, supervise native coding sessions, and stream Claude Code, Codex, and Gemini fan-outs.",
		},
		Operations: ops,
	}
}

type stdioRPCClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr bytes.Buffer
}

func startRealMCPProcess(t *testing.T, bin, workspace, home string, extraEnv ...string) *stdioRPCClient {
	t.Helper()
	cmd := exec.Command(bin, "mcp")
	cmd.Dir = workspace
	cmd.Env = append(os.Environ(), "HARNESS_ROUTER_HOME="+home)
	cmd.Env = append(cmd.Env, extraEnv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	c := &stdioRPCClient{t: t, cmd: cmd, stdin: stdin, stdout: bufio.NewReader(stdoutPipe)}
	cmd.Stderr = &c.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mcp: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return c
}

func (c *stdioRPCClient) send(id any, method string, params object) {
	c.t.Helper()
	req := object{"jsonrpc": "2.0", "method": method, "params": params}
	if id != nil {
		req["id"] = id
	}
	raw, err := json.Marshal(req)
	if err != nil {
		c.t.Fatalf("marshal request: %v", err)
	}
	raw = append(raw, '\n')
	if _, err := c.stdin.Write(raw); err != nil {
		c.t.Fatalf("write request: %v", err)
	}
}

func (c *stdioRPCClient) recv() object {
	c.t.Helper()
	line, err := c.stdout.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("read response: %v (stderr=%q)", err, c.stderr.String())
	}
	var resp object
	if err := json.Unmarshal(line, &resp); err != nil {
		c.t.Fatalf("decode response %q: %v", string(line), err)
	}
	return resp
}

func (c *stdioRPCClient) initialize() {
	c.t.Helper()
	c.send(1, "initialize", object{"protocolVersion": handshakeVersion})
	resp := c.recv()
	if resp["error"] != nil {
		c.t.Fatalf("initialize error: %v", resp)
	}
	res := resp["result"].(object)
	if res["protocolVersion"] != handshakeVersion {
		c.t.Fatalf("unexpected protocolVersion: %v", res["protocolVersion"])
	}
	c.send(nil, "notifications/initialized", object{})
}

func (c *stdioRPCClient) callTool(id any, name string, args object) object {
	c.t.Helper()
	c.send(id, "tools/call", object{"name": name, "arguments": args})
	resp := c.recv()
	if resp["error"] != nil {
		c.t.Fatalf("tools/call %s rpc error: %v", name, resp)
	}
	return resp["result"].(object)
}

func TestReadOnlyGuardsAndAuditWriter(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	mem := audit.NewMemoryWriter()
	rd, w := io.Pipe()
	out, wr := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := ServeWithOptions(ctx, rd, wr, cwd, stubExecutor(), ServeOptions{ReadOnly: true, Audit: mem})
		_ = wr.Close()
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		_ = w.Close()
		_ = out.Close()
		<-done
	})

	c := &client{t: t, input: w, read: json.NewDecoder(out), cwd: cwd}
	c.legacy()

	// Read tool succeeds in read-only mode.
	readRes := c.call(10, "get_config", object{})
	if readRes["isError"] != false {
		t.Fatalf("expected get_config to succeed in read-only mode: %v", readRes)
	}

	// Write tool is blocked in read-only mode and audited.
	rev := strings.Repeat("a", 64)
	c.send(11, "tools/call", object{
		"name":      "apply_rules",
		"arguments": object{"revision": rev, "rules": []any{}},
		"_meta":     object{guards.RequestIDHeader: "req-ro-1"},
	})
	blocked := c.response()["result"].(object)
	if blocked["isError"] != true {
		t.Fatalf("expected apply_rules to be blocked in read-only mode: %v", blocked)
	}
	entries := mem.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected 1 audit entry, got %d", len(entries))
	}
	if entries[0].Status != audit.StatusBlocked || entries[0].Tool != "apply_rules" || entries[0].RequestID != "req-ro-1" || !entries[0].ReadOnly || !entries[0].Write {
		t.Fatalf("unexpected blocked audit entry: %+v", entries[0])
	}
}

func TestPerRequestReadOnlyMetaAndWriteAudit(t *testing.T) {
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	mem := audit.NewMemoryWriter()
	rd, w := io.Pipe()
	out, wr := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := ServeWithOptions(ctx, rd, wr, cwd, stubExecutor(), ServeOptions{ReadOnly: false, Audit: mem})
		_ = wr.Close()
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		_ = w.Close()
		_ = out.Close()
		<-done
	})

	c := &client{t: t, input: w, read: json.NewDecoder(out), cwd: cwd}
	c.legacy()

	rev := strings.Repeat("a", 64)
	// Per-request x-mcp-read-only header blocks a write tool.
	c.send(20, "tools/call", object{
		"name":      "reset_rules",
		"arguments": object{"revision": rev},
		"_meta":     object{guards.ReadOnlyHeader: "true"},
	})
	if res := c.response()["result"].(object); res["isError"] != true {
		t.Fatalf("expected x-mcp-read-only to block reset_rules: %v", res)
	}

	// Normal write call succeeds and emits an OK audit entry.
	res := c.call(21, "reset_rules", object{"revision": rev})
	if res["isError"] != false {
		t.Fatalf("expected reset_rules to succeed: %v", res)
	}

	// Write call with invalid args fails and emits an error audit entry.
	errRes := c.call(22, "reset_rules", object{"unknown": true})
	if errRes["isError"] != true {
		t.Fatalf("expected invalid args to fail: %v", errRes)
	}

	entries := mem.Entries()
	if len(entries) != 3 {
		t.Fatalf("expected 3 audit entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Status != audit.StatusBlocked || entries[1].Status != audit.StatusOK || entries[2].Status != audit.StatusError {
		t.Fatalf("unexpected audit statuses: %+v", entries)
	}
}

func TestLayer3BlackBoxStdioTCKAndCLIMCPParity(t *testing.T) {
	bin := buildRealBinary(t)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()

	// 1. Live stdio TCK against real binary.
	proc := startRealMCPProcess(t, bin, workspace, home)
	proc.initialize()

	proc.send(2, "tools/list", object{})
	listResp := proc.recv()
	tools := listResp["result"].(object)["tools"].([]any)
	if len(tools) != len(catalog()) {
		t.Fatalf("expected %d tools, got %d", len(catalog()), len(tools))
	}

	mcpConfig := proc.callTool(3, "get_config", object{})
	if mcpConfig["isError"] != false {
		t.Fatalf("get_config failed: %v", mcpConfig)
	}
	mcpRules := proc.callTool(4, "get_rules", object{})
	if mcpRules["isError"] != false {
		t.Fatalf("get_rules failed: %v", mcpRules)
	}
	mcpSchema := proc.callTool(5, "rule_schema", object{})
	if mcpSchema["isError"] != false {
		t.Fatalf("rule_schema failed: %v", mcpSchema)
	}

	// 2. Deep JSON parity: CLI (`<bin> config get` & `<bin> rules get`) == MCP (`get_config` & `get_rules`).
	runCLI := func(args ...string) any {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = workspace
		cmd.Env = append(os.Environ(), "HARNESS_ROUTER_HOME="+home)
		cmd.Stdin = strings.NewReader("{}")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("cli %v failed: %v", args, err)
		}
		var parsed any
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("cli %v invalid json %q: %v", args, string(out), err)
		}
		return parsed
	}

	cliConfig := runCLI("config", "get")
	if !reflect.DeepEqual(cliConfig, mcpConfig["structuredContent"]) {
		t.Fatalf("CLI config get != MCP get_config\nCLI: %#v\nMCP: %#v", cliConfig, mcpConfig["structuredContent"])
	}
	cliRules := runCLI("rules", "get")
	if !reflect.DeepEqual(cliRules, mcpRules["structuredContent"]) {
		t.Fatalf("CLI rules get != MCP get_rules\nCLI: %#v\nMCP: %#v", cliRules, mcpRules["structuredContent"])
	}

	// 3. Read-only mode + JSONL audit log verification on real binary.
	auditPath := filepath.Join(t.TempDir(), "mcp-audit.jsonl")
	roProc := startRealMCPProcess(t, bin, workspace, home,
		ReadOnlyEnv+"=true",
		AuditLogEnv+"="+auditPath,
	)
	roProc.initialize()
	if res := roProc.callTool(10, "get_config", object{}); res["isError"] != false {
		t.Fatalf("get_config should succeed in read-only mode: %v", res)
	}
	rev := strings.Repeat("a", 64)
	if res := roProc.callTool(11, "apply_changes", object{"revision": rev, "reset_work_types": true}); res["isError"] != true {
		t.Fatalf("apply_changes should be blocked in read-only mode: %v", res)
	}
	if res := roProc.callTool(12, "apply_rules", object{"revision": rev, "rules": []any{}}); res["isError"] != true {
		t.Fatalf("apply_rules should be blocked in read-only mode: %v", res)
	}
	_ = roProc.stdin.Close()
	if err := roProc.cmd.Wait(); err != nil {
		t.Fatalf("read-only mcp process exit error: %v", err)
	}

	auditBytes, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(auditBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 audit lines, got %d: %s", len(lines), string(auditBytes))
	}
	for i, wantTool := range []string{"apply_changes", "apply_rules"} {
		var entry audit.Entry
		if err := json.Unmarshal([]byte(lines[i]), &entry); err != nil {
			t.Fatalf("decode audit line %d: %v", i, err)
		}
		if entry.Status != audit.StatusBlocked || entry.Tool != wantTool || !entry.ReadOnly || !entry.Write {
			t.Fatalf("unexpected audit entry %d: %+v", i, entry)
		}
	}
}

func TestLayer4GoldenToolSchemaParity(t *testing.T) {
	if err := ValidateCatalogInvariants(); err != nil {
		t.Fatalf("mcp-kit-go tool invariants failed: %v", err)
	}

	specPath := filepath.Join(repoRoot(t), "operations.spec.json")
	if os.Getenv("UPDATE_OPERATIONS_SPEC") == "1" {
		doc := buildExpectedOperationSpec(t)
		raw, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(specPath, append(raw, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}

	rawSpec, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read operations.spec.json: %v", err)
	}
	var spec operationSpecDocument
	if err := json.Unmarshal(rawSpec, &spec); err != nil {
		t.Fatalf("decode operations.spec.json: %v", err)
	}

	if spec.SpecVersion != "1.0.0" {
		t.Fatalf("specVersion = %q, want 1.0.0", spec.SpecVersion)
	}
	if spec.Service.Name != "harness-router" || spec.Service.Version != bundle.PackageVersion() {
		t.Fatalf("unexpected service metadata: %+v", spec.Service)
	}

	c := fixture(t)
	c.legacy()
	c.send(2, "tools/list", object{})
	liveTools := c.response()["result"].(object)["tools"].([]any)

	specByName := make(map[string]operationSpecItem, len(spec.Operations))
	specNames := make([]string, 0, len(spec.Operations))
	for _, op := range spec.Operations {
		if _, dup := specByName[op.MCP.Name]; dup {
			t.Fatalf("duplicate MCP tool in operations.spec.json: %s", op.MCP.Name)
		}
		specByName[op.MCP.Name] = op
		specNames = append(specNames, op.MCP.Name)
		if len(op.CLI.Path) != 2 {
			t.Fatalf("operation %s must declare [group, verb] cli.path, got %v", op.ID, op.CLI.Path)
		}
		group, verb := op.CLI.Path[0], op.CLI.Path[1]
		if group != "config" && group != "rules" && !operation.Known(group, verb) {
			t.Fatalf("operation %s cli.path %v is not known in internal/operation", op.ID, op.CLI.Path)
		}
	}

	liveByName := make(map[string]object, len(liveTools))
	liveNames := make([]string, 0, len(liveTools))
	for _, item := range liveTools {
		def := item.(object)
		name := def["name"].(string)
		liveByName[name] = def
		liveNames = append(liveNames, name)
	}

	slices.Sort(specNames)
	slices.Sort(liveNames)
	if !slices.Equal(specNames, liveNames) {
		t.Fatalf("sorted tool names mismatch\nspec: %v\nlive: %v", specNames, liveNames)
	}

	for _, name := range liveNames {
		op := specByName[name]
		def := liveByName[name]
		if !reflect.DeepEqual(normalizeJSON(t, op.InputSchema), normalizeJSON(t, def["inputSchema"])) {
			t.Fatalf("inputSchema drift for tool %s", name)
		}
		if op.MCP.Description != def["description"] {
			t.Fatalf("description drift for tool %s", name)
		}
		ann := def["annotations"].(object)
		wantReadOnly := op.Policy.Access == "read"
		if ann["readOnlyHint"] != wantReadOnly || ann["destructiveHint"] != !wantReadOnly {
			t.Fatalf("policy/annotation mismatch for tool %s: policy=%s annotations=%v", name, op.Policy.Access, ann)
		}
	}
}

func TestLayer5RealLauncherSmokeTest(t *testing.T) {
	bin := buildRealBinary(t)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()

	proc := startRealMCPProcess(t, bin, workspace, home)
	proc.initialize()

	proc.send(2, "tools/list", object{})
	listResp := proc.recv()
	if listResp["error"] != nil {
		t.Fatalf("tools/list failed: %v", listResp)
	}
	if len(listResp["result"].(object)["tools"].([]any)) == 0 {
		t.Fatal("tools/list returned empty catalog")
	}

	res := proc.callTool(3, "get_config", object{})
	if res["isError"] != false {
		t.Fatalf("get_config failed: %v", res)
	}

	if err := proc.stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- proc.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("mcp process exited with error after EOF: %v (stderr=%q)", err, proc.stderr.String())
		}
	case <-time.After(5 * time.Second):
		_ = proc.cmd.Process.Kill()
		t.Fatal("mcp process did not exit cleanly on EOF")
	}
}
