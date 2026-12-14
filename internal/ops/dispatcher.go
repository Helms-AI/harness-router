// Package ops provides shared in-process operation dispatch for both the CLI
// and the MCP server.
package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/operation"
)

// Request describes a single typed router operation invocation.
type Request struct {
	Group     string          `json:"group"`
	Verb      string          `json:"verb"`
	Cwd       string          `json:"cwd"`
	Arguments json.RawMessage `json:"arguments"`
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
}

// NewDispatcher creates a Dispatcher bound to the given router state home and
// executable path (used only if the background daemon needs to be started).
func NewDispatcher(home, exe string) *Dispatcher {
	return &Dispatcher{Home: home, Executable: exe}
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
	switch req.Group {
	case "config":
		return WriteConfigError(out, RunConfig(ctx, home, req.Cwd, req.Verb, bytes.NewReader(args), out))
	case "rules":
		return WriteConfigError(out, RunRules(ctx, home, req.Cwd, req.Verb, bytes.NewReader(args), out))
	default:
		if !operation.Known(req.Group, req.Verb) {
			return WriteOperationError(out, errors.New("unsupported operation"))
		}
		err := RunOperation(ctx, OperationRequest{
			Home:       home,
			Cwd:        req.Cwd,
			Executable: d.Executable,
			Group:      req.Group,
			Action:     req.Verb,
			Arguments:  args,
		}, out)
		return WriteOperationError(out, err)
	}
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
