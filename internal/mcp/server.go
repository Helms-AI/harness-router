package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	bundle "github.com/Helms-AI/harness-router"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ops"
	"github.com/Helms-AI/mcp-kit-go/audit"
	"github.com/Helms-AI/mcp-kit-go/guards"
)

const (
	modernVersion    = "2026-07-28"
	handshakeVersion = "2025-11-25"
	maxFrame         = 2 << 20
	maxCalls         = 8
	// ReadOnlyEnv enables read-only gating for mutating MCP tools.
	ReadOnlyEnv = ops.ReadOnlyEnv
	// AuditLogEnv points to an optional JSONL file where mutating MCP tool calls are audited.
	AuditLogEnv = ops.AuditLogEnv
)

// ServeOptions configures optional mcp-kit-go runtime guards and audit logging for ServeWithOptions.
type ServeOptions struct {
	ReadOnly bool
	Audit    audit.Writer
}

var supported = []string{modernVersion, handshakeVersion, "2025-06-18", "2025-03-26", "2024-11-05"}

type request struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type server struct {
	ctx      context.Context
	stop     context.CancelFunc
	exec     ops.Executor
	cwd      launchDir
	out      *json.Encoder
	tools    []tool
	legacy   string
	readOnly bool
	audit    audit.Writer
	mu       sync.Mutex
	writeMu  sync.Mutex
	writeErr error
	calls    map[string]context.CancelFunc
	pending  int // includes completed calls waiting for the stdio writer
	wg       sync.WaitGroup
}

// Serve binds the stdio session to one existing directory and dispatches all
// tool calls in-process via internal/ops. An executable and working directory
// come only from the launcher; tool arguments cannot set them.
func Serve(ctx context.Context, in io.Reader, out io.Writer, exe, cwd string) error {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(cwd) {
		return errors.New("MCP requires an absolute CLI executable and launch directory")
	}
	opts := ServeOptions{
		ReadOnly: ops.IsReadOnlyFromEnv(os.Getenv),
	}
	if auditPath := strings.TrimSpace(os.Getenv(AuditLogEnv)); auditPath != "" {
		w, err := audit.NewJSONLFileWriter(auditPath)
		if err != nil {
			return err
		}
		defer func() { _ = w.Close() }()
		opts.Audit = w
	}
	return ServeWithOptions(ctx, in, out, cwd, ops.NewDispatcher(config.Home(), exe), opts)
}

// ServeWithExecutor binds the stdio session to one existing directory and
// dispatches all tool calls through exec in-process.
func ServeWithExecutor(ctx context.Context, in io.Reader, out io.Writer, cwd string, exec ops.Executor) error {
	return ServeWithOptions(ctx, in, out, cwd, exec, ServeOptions{
		ReadOnly: ops.IsReadOnlyFromEnv(os.Getenv),
	})
}

// ServeWithOptions binds the stdio session with explicit read-only and audit options.
func ServeWithOptions(ctx context.Context, in io.Reader, out io.Writer, cwd string, exec ops.Executor, opts ServeOptions) error {
	if !filepath.IsAbs(cwd) {
		return errors.New("MCP requires an absolute launch directory")
	}
	if exec == nil {
		return errors.New("MCP requires an operation executor")
	}
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return errors.New("MCP launch directory is unavailable")
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return errors.New("MCP launch directory is not a directory")
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	location := launchDir{path: dir, identity: st}
	writer := opts.Audit
	if writer == nil {
		writer = audit.NopWriter{}
	}
	s := server{
		ctx:      ctx,
		stop:     stop,
		exec:     exec,
		cwd:      location,
		out:      json.NewEncoder(out),
		tools:    catalog(),
		readOnly: opts.ReadOnly,
		audit:    writer,
		calls:    make(map[string]context.CancelFunc),
	}
	if closer, ok := in.(io.Closer); ok {
		done := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer done()
	}
	r := bufio.NewReader(in)
	for ctx.Err() == nil {
		line, readErr := frame(r)
		if errors.Is(readErr, errFrameSize) {
			s.fail(nil, -32600, "Request exceeds the stdio frame limit.", nil)
			continue
		}
		if len(line) != 0 {
			s.dispatch(line)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && ctx.Err() == nil {
				err = readErr
				stop()
			}
			break
		}
	}
	s.wg.Wait()
	if s.writeErr != nil {
		return s.writeErr
	}
	if err != nil {
		return err
	}
	return ctx.Err()
}

var errFrameSize = errors.New("oversized MCP frame")

func frame(r *bufio.Reader) ([]byte, error) {
	var b bytes.Buffer
	full := false
	for {
		chunk, err := r.ReadSlice('\n')
		if len(chunk) > maxFrame-b.Len() {
			full = true
		}
		if !full {
			b.Write(chunk)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if full {
			return nil, errFrameSize
		}
		return bytes.TrimSpace(b.Bytes()), err
	}
}

func (s *server) send(value object) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeErr == nil {
		s.writeErr = s.out.Encode(value)
		if s.writeErr != nil {
			s.stop()
		}
	}
}

func (s *server) fail(id json.RawMessage, code int, message string, data object) {
	e := object{"code": code, "message": message}
	if data != nil {
		e["data"] = data
	}
	s.send(object{"jsonrpc": "2.0", "id": id, "error": e})
}

func identity() object {
	return object{"name": "harness-router-mcp", "version": bundle.PackageVersion()}
}
func capabilities() object { return object{"tools": object{}} }

func (s *server) reply(id json.RawMessage, result object, version string) {
	if version == modernVersion {
		result["resultType"] = "complete"
		result["_meta"] = object{"io.modelcontextprotocol/serverInfo": identity()}
	}
	if version == "2024-11-05" || version == "2025-03-26" {
		delete(result, "structuredContent")
	}
	s.send(object{"jsonrpc": "2.0", "id": id, "result": result})
}

func requestKey(raw json.RawMessage) (string, bool) {
	id := textID(raw)
	if strings.HasPrefix(id, "\"") {
		var str string
		if json.Unmarshal(raw, &str) == nil {
			return "s:" + str, true
		}
	}
	if _, err := strconv.ParseInt(id, 10, 64); err == nil {
		return "n:" + id, true
	}
	return "", false
}

func (s *server) dispatch(line []byte) {
	var q request
	if !json.Valid(line) {
		s.fail(nil, -32700, "Malformed JSON.", nil)
		return
	}
	if json.Unmarshal(line, &q) != nil || q.Version != "2.0" || q.Method == "" {
		s.fail(nil, -32600, "Invalid JSON-RPC request.", nil)
		return
	}
	if q.ID == nil {
		if q.Method == "notifications/cancelled" {
			var p struct {
				ID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(q.Params, &p) == nil {
				key, _ := requestKey(p.ID)
				s.mu.Lock()
				cancel := s.calls[key]
				s.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			}
		}
		return
	}
	key, ok := requestKey(q.ID)
	if !ok {
		s.fail(nil, -32600, "Invalid request ID.", nil)
		return
	}
	var p struct {
		Version string                     `json:"protocolVersion"`
		Meta    map[string]json.RawMessage `json:"_meta"`
		Cursor  string                     `json:"cursor"`
		Name    string                     `json:"name"`
		Args    json.RawMessage            `json:"arguments"`
	}
	if len(q.Params) > 0 && (q.Params[0] != '{' || json.Unmarshal(q.Params, &p) != nil) {
		s.fail(q.ID, -32602, "Invalid method parameters.", nil)
		return
	}
	version := s.legacy
	if raw, ok := p.Meta["io.modelcontextprotocol/protocolVersion"]; ok {
		var modern string
		if json.Unmarshal(raw, &modern) != nil || modern != modernVersion {
			s.fail(q.ID, -32022, "Unsupported protocol version.", object{"supported": supported, "requested": modern})
			return
		}
		var caps map[string]json.RawMessage
		if json.Unmarshal(p.Meta["io.modelcontextprotocol/clientCapabilities"], &caps) != nil || caps == nil {
			s.fail(q.ID, -32602, "Modern MCP requests require client capabilities.", nil)
			return
		}
		version = modern
	}
	switch q.Method {
	case "initialize":
		if version == modernVersion || p.Version == "" {
			s.fail(q.ID, -32602, "A legacy initialization requires a protocolVersion.", nil)
			return
		}
		s.legacy = handshakeVersion
		if validVersion(p.Version) {
			s.legacy = p.Version
		}
		s.reply(q.ID, object{"protocolVersion": s.legacy, "serverInfo": identity(), "capabilities": capabilities()}, s.legacy)
		return
	case "server/discover":
		if version != modernVersion {
			s.fail(q.ID, -32602, "Discovery requires modern request metadata.", nil)
			return
		}
		s.reply(q.ID, object{"supportedVersions": supported, "capabilities": capabilities(), "ttlMs": 60000, "cacheScope": "public"}, version)
		return
	case "ping":
		s.reply(q.ID, object{}, version)
		return
	}
	if version == "" {
		s.fail(q.ID, -32002, "Initialize the MCP session or send modern request metadata.", nil)
		return
	}
	switch q.Method {
	case "tools/list":
		if p.Cursor != "" {
			s.fail(q.ID, -32602, "Unknown tools cursor.", nil)
			return
		}
		tools := make([]object, 0, len(s.tools))
		for _, t := range s.tools {
			tools = append(tools, t.definition())
		}
		result := object{"tools": tools}
		if version == modernVersion {
			result["ttlMs"] = 60000
			result["cacheScope"] = "public"
		}
		s.reply(q.ID, result, version)
	case "tools/call":
		t := toolByName(s.tools, p.Name)
		if t == nil {
			s.fail(q.ID, -32602, "Unknown tool.", nil)
			return
		}
		reqReadOnly := s.readOnly || metaReadOnly(p.Meta)
		reqID := metaRequestID(p.Meta)
		s.startWithPolicy(key, q.ID, t, p.Args, version, reqReadOnly, reqID)
	default:
		s.fail(q.ID, -32601, "Method not found.", nil)
	}
}

func metaReadOnly(meta map[string]json.RawMessage) bool {
	if len(meta) == 0 {
		return false
	}
	raw, ok := meta[guards.ReadOnlyHeader]
	if !ok {
		return false
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return ops.IsReadOnlyEnv(str)
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	return false
}

func metaRequestID(meta map[string]json.RawMessage) string {
	if len(meta) > 0 {
		if raw, ok := meta[guards.RequestIDHeader]; ok {
			var id string
			if json.Unmarshal(raw, &id) == nil && strings.TrimSpace(id) != "" {
				return strings.TrimSpace(id)
			}
		}
	}
	return guards.NewRequestID()
}

func (s *server) recordAudit(ctx context.Context, t *tool, reqID string, readOnly bool, status string, durationMS int64, errMsg string) {
	if s.audit == nil {
		return
	}
	_ = s.audit.Write(ctx, audit.Entry{
		Timestamp:  time.Now().UTC(),
		RequestID:  reqID,
		Tool:       t.name,
		Operation:  t.group + "." + t.verb,
		Caller:     "mcp",
		ReadOnly:   readOnly,
		Write:      t.write,
		Status:     status,
		DurationMS: durationMS,
		Error:      errMsg,
	})
}

func (s *server) start(key string, id json.RawMessage, t *tool, args json.RawMessage, version string) {
	s.startWithPolicy(key, id, t, args, version, s.readOnly, guards.NewRequestID())
}

func (s *server) startWithPolicy(key string, id json.RawMessage, t *tool, args json.RawMessage, version string, readOnly bool, reqID string) {
	if readOnly && t.write {
		s.recordAudit(s.ctx, t, reqID, true, audit.StatusBlocked, 0, ops.ErrReadOnlyMode.Error())
		s.reply(id, toolError("Tool "+strconv.Quote(t.name)+" is disabled in read-only mode ("+ReadOnlyEnv+")."), version)
		return
	}
	s.mu.Lock()
	if s.calls[key] != nil {
		s.mu.Unlock()
		s.fail(id, -32600, "Request ID is already active.", nil)
		return
	}
	if s.pending >= maxCalls {
		s.mu.Unlock()
		s.reply(id, toolError("Too many active CLI requests. Retry after a request completes."), version)
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.calls[key] = cancel
	s.pending++
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		started := time.Now()
		result := t.call(ctx, s.exec, s.cwd, args)
		if t.write {
			status := audit.StatusOK
			errMsg := ""
			if isErr, _ := result["isError"].(bool); isErr {
				status = audit.StatusError
				errMsg = "tool call returned error"
			}
			s.recordAudit(ctx, t, reqID, readOnly, status, time.Since(started).Milliseconds(), errMsg)
		}
		// Remove this generation before publishing its response; responders
		// can immediately reuse their request ID after reading the result.
		s.mu.Lock()
		delete(s.calls, key)
		s.mu.Unlock()
		cancel()
		s.reply(id, result, version)
		s.mu.Lock()
		s.pending--
		s.mu.Unlock()
	}()
}
