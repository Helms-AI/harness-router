// Package ops provides shared in-process operation dispatch for both the CLI
// and the MCP server.
package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/operation"
	"github.com/Helms-AI/mcp-kit-go/audit"
	"github.com/Helms-AI/mcp-kit-go/guards"
)

const (
	// ReadOnlyEnv enables read-only gating across CLI and MCP surfaces.
	ReadOnlyEnv = "HARNESS_ROUTER_READ_ONLY"
	// AuditLogEnv points to an optional JSONL file where mutating calls are audited.
	AuditLogEnv = "HARNESS_ROUTER_AUDIT_LOG"
)

// ErrReadOnlyMode is returned when a mutating operation is invoked while read-only mode is active.
var ErrReadOnlyMode = errors.New("operation blocked in read-only mode")

var writeActions = map[string][]string{
	"config":  {"apply"},
	"rules":   {"apply", "reset"},
	"harness": {"set-profile", "reset-profile", "install", "login", "ensure", "cancel"},
	"session": {"start", "claim", "release", "send", "approve", "interrupt", "stop", "retry"},
	"fanout":  {"run", "retry", "synthesize", "share"},
	"jobs":    {"cancel", "retry"},
}

// IsWrite reports whether (group, verb) mutates state or triggers side effects.
func IsWrite(group, verb string) bool { return slices.Contains(writeActions[group], verb) }

// IsReadOnlyEnv parses a read-only toggle value using mcp-kit-go guards semantics.
func IsReadOnlyEnv(value string) bool {
	if value == "" {
		return false
	}
	h := make(http.Header, 1)
	h.Set(guards.ReadOnlyHeader, value)
	return guards.IsReadOnlyRequest(h)
}

// IsReadOnlyFromEnv reports whether ReadOnlyEnv is enabled via getenv.
func IsReadOnlyFromEnv(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	return IsReadOnlyEnv(getenv(ReadOnlyEnv))
}

// Request describes a single typed router operation invocation.
type Request struct {
	Group     string          `json:"group"`
	Verb      string          `json:"verb"`
	Cwd       string          `json:"cwd"`
	Arguments json.RawMessage `json:"arguments"`
	ReadOnly  bool            `json:"read_only,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Caller    string          `json:"caller,omitempty"`
}

// Executor dispatches a typed router operation in-process and writes its JSON
// response payload to out.
type Executor interface {
	Execute(ctx context.Context, req Request, out io.Writer) error
}

// ExecutorFunc adapts a function to the Executor interface.
type ExecutorFunc func(ctx context.Context, req Request, out io.Writer) error

// Execute implements Executor.
func (f ExecutorFunc) Execute(ctx context.Context, req Request, out io.Writer) error {
	return f(ctx, req, out)
}

// ErrorDetail is the structured error body emitted for config and rules commands.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ConfigErrorEnvelope wraps ErrorDetail for JSON serialization.
type ConfigErrorEnvelope struct {
	Error ErrorDetail `json:"error"`
}

// OperationErrorEnvelope wraps an operation error message for JSON serialization.
type OperationErrorEnvelope struct {
	Error string `json:"error"`
}

// Dispatcher executes router operations directly in-process against the local
// configuration store, harness registry, and router daemon control API.
type Dispatcher struct {
	Home       string
	Executable string
	ReadOnly   bool
	Audit      audit.Writer
	Caller     string
}

// NewDispatcher creates a Dispatcher bound to the given router state home and
// executable path (used only if the background daemon needs to be started).
func NewDispatcher(home, exe string) *Dispatcher {
	return &Dispatcher{Home: home, Executable: exe}
}

func (d *Dispatcher) recordAudit(ctx context.Context, req Request, readOnly bool, status string, durationMS int64, errMsg string) {
	if d.Audit == nil {
		return
	}
	reqID := req.RequestID
	if reqID == "" {
		reqID = guards.NewRequestID()
	}
	caller := req.Caller
	if caller == "" {
		caller = d.Caller
	}
	if caller == "" {
		caller = "cli"
	}
	_ = d.Audit.Write(ctx, audit.Entry{
		Timestamp:  time.Now().UTC(),
		RequestID:  reqID,
		Tool:       req.Tool,
		Operation:  req.Group + "." + req.Verb,
		Caller:     caller,
		ReadOnly:   readOnly,
		Write:      IsWrite(req.Group, req.Verb),
		Status:     status,
		DurationMS: durationMS,
		Error:      errMsg,
	})
}

// Execute dispatches req to the matching in-process handler and writes the
// bounded JSON response (or structured JSON error envelope) to out.
func (d *Dispatcher) Execute(ctx context.Context, req Request, out io.Writer) error {
	home := d.Home
	if home == "" {
		home = config.Home()
	}
	args := req.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	readOnly := d.ReadOnly || req.ReadOnly
	isWrite := IsWrite(req.Group, req.Verb)
	if readOnly && isWrite {
		d.recordAudit(ctx, req, true, audit.StatusBlocked, 0, ErrReadOnlyMode.Error())
		if req.Group == "config" || req.Group == "rules" {
			return WriteConfigError(out, ErrReadOnlyMode)
		}
		return WriteOperationError(out, ErrReadOnlyMode)
	}

	started := time.Now()
	var err error
	switch req.Group {
	case "config":
		err = WriteConfigError(out, RunConfig(ctx, home, req.Cwd, req.Verb, bytes.NewReader(args), out))
	case "rules":
		err = WriteConfigError(out, RunRules(ctx, home, req.Cwd, req.Verb, bytes.NewReader(args), out))
	default:
		if !operation.Known(req.Group, req.Verb) {
			return WriteOperationError(out, errors.New("unsupported operation"))
		}
		opErr := RunOperation(ctx, OperationRequest{
			Home:       home,
			Cwd:        req.Cwd,
			Executable: d.Executable,
			Group:      req.Group,
			Action:     req.Verb,
			Arguments:  args,
		}, out)
		err = WriteOperationError(out, opErr)
	}
	if isWrite {
		status := audit.StatusOK
		errMsg := ""
		if err != nil {
			status = audit.StatusError
			errMsg = err.Error()
		}
		d.recordAudit(ctx, req, readOnly, status, time.Since(started).Milliseconds(), errMsg)
	}
	return err
}

// WriteConfigError emits a bounded, structured JSON error payload to out for
// config and rules commands and returns a sanitized error.
func WriteConfigError(out io.Writer, err error) error {
	if err == nil {
		return nil
	}
	code, message := "invalid_request", err.Error()
	var pathErr *os.PathError
	var linkErr *os.LinkError
	switch {
	case errors.Is(err, ErrReadOnlyMode):
		code, message = "read_only_mode", "Operation is disabled while read-only mode is active."
	case errors.Is(err, config.ErrRoutingConflict):
		code, message = "revision_conflict", "The configuration changed. Read the current revision and retry the draft."
	case errors.Is(err, config.ErrDecisionVerification):
		code, message = "verification_failed", "Decision model verification failed. Check availability, credentials, and confidence."
	case errors.Is(err, config.ErrSetupRequired):
		code, message = "setup_required", "Select and verify a decision model before routing."
	case errors.As(err, &pathErr), errors.As(err, &linkErr):
		code, message = "configuration_unavailable", "Could not read or write the router configuration."
	}
	if len(message) > 512 {
		message = "The configuration request could not be completed."
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(ConfigErrorEnvelope{Error: ErrorDetail{Code: code, Message: message}})
	return errors.New(message)
}

// WriteOperationError emits a JSON error payload to out for operation commands.
func WriteOperationError(out io.Writer, err error) error {
	if err == nil {
		return nil
	}
	_ = json.NewEncoder(out).Encode(OperationErrorEnvelope{Error: err.Error()})
	return err
}

// LoadStore loads the configuration store from home.
func LoadStore(home string) (*config.Store, error) {
	s := &config.Store{}
	if err := s.Reload(home); err != nil {
		return nil, err
	}
	return s, nil
}

// CheckReady verifies that router setup has been completed and verified.
func CheckReady(home string) error {
	store, err := LoadStore(home)
	if err != nil {
		return errors.New("Router setup is required. Run harness-router setup to select and verify a decision model")
	}
	if !store.Load().SetupVerified() {
		return errors.New("Router setup is required. Run harness-router setup to select and verify a decision model")
	}
	return nil
}

var envMu sync.Mutex

func loadEnvLocked(home string) error {
	envMu.Lock()
	defer envMu.Unlock()
	return config.LoadEnv(home)
}

// EnsureRouterToken ensures HARNESS_ROUTER_TOKEN is present in the environment
// or persisted in home/.env with 0600 permissions.
func EnsureRouterToken(home string) error {
	envMu.Lock()
	defer envMu.Unlock()
	if config.Token() != "" {
		return nil
	}
	if _, set := os.LookupEnv("HARNESS_ROUTER_TOKEN"); set {
		return errors.New("HARNESS_ROUTER_TOKEN is explicitly empty; remove its empty assignment or supply a nonempty token")
	}
	path := filepath.Join(home, ".env")
	key := "HARNESS_ROUTER_TOKEN=" + config.Random() + "\n"
	if err := writeExclusive(path, []byte(key)); err != nil {
		if !os.IsExist(err) {
			return err
		}
		if err := config.SecretFile(path); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		_, writeErr := io.WriteString(f, "\n"+key)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	}
	if err := config.LoadEnv(home); err != nil {
		return err
	}
	if config.Token() == "" {
		return errors.New("set HARNESS_ROUTER_TOKEN in the existing private environment file")
	}
	return nil
}

func writeExclusive(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func resolveCwd(cwd string) (string, error) {
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(cwd)
}
