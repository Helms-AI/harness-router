package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/harnesses"
	"github.com/ryanhelms/harness-router/internal/operation"
	"github.com/ryanhelms/harness-router/internal/service"
	"github.com/ryanhelms/harness-router/internal/sessions"
	"github.com/ryanhelms/harness-router/internal/spi"
)

const (
	agentInvocationProviderID      = "harness-router"
	agentInvocationContractVersion = "0.1.0"
)

// InvocationBackend abstracts execution of agent-invocation@0.1 operations
// (Strategy pattern) so unit tests can verify wire framing and validation
// without spawning live daemon processes.
type InvocationBackend interface {
	ListTargets(ctx context.Context, cwd string, params spi.AgentInvocationListTargetsParams) (spi.AgentInvocationListTargetsResult, error)
	InvokeTurn(ctx context.Context, cwd string, params spi.AgentInvocationInvokeTurnParams) (spi.AgentInvocationInvokeTurnResult, error)
	Fanout(ctx context.Context, cwd string, params spi.AgentInvocationFanoutParams) (spi.AgentInvocationFanoutResult, error)
	ListSessions(ctx context.Context, cwd string, params spi.AgentInvocationListSessionsParams) (spi.AgentInvocationListSessionsResult, error)
}

// InvocationProvider serves agent-invocation@0.1 requests over NDJSON stdio.
type InvocationProvider struct {
	Home    string
	Cwd     string
	Backend InvocationBackend
}

// NewInvocationProvider constructs a provider backed by the local harness-router services.
func NewInvocationProvider(home, cwd string) *InvocationProvider {
	return &InvocationProvider{
		Home:    home,
		Cwd:     cwd,
		Backend: &routerInvocationBackend{home: home},
	}
}

// AgentInvocationDescriptor builds the exec provider descriptor for agent-invocation@0.1.
func AgentInvocationDescriptor(exePath, pluginVersion string) spi.ProviderDescriptor {
	if pluginVersion == "" {
		pluginVersion = version
	}
	enabled := true
	return spi.ProviderDescriptor{
		SPIVersion:      spi.Version,
		Contract:        spi.ContractAgentInvocation,
		ContractVersion: agentInvocationContractVersion,
		ID:              agentInvocationProviderID,
		Name:            "Harness Router",
		Version:         pluginVersion,
		Enabled:         &enabled,
		Priority:        100,
		Stage:           "default",
		Features:        []string{"list-targets", "invoke-turn", "fanout", "list-sessions"},
		Transport:       spi.TransportExec,
		Exec: &spi.ExecTransportConfig{
			Command:   exePath,
			Args:      []string{"spi-provider", "--contract", spi.ContractAgentInvocation},
			TimeoutMs: 305000,
		},
		Metadata: &spi.ProviderMetadata{
			RegisteredBy: "Helms-AI/harness-router@" + pluginVersion,
		},
	}
}

// RegisterSPIProviders registers harness-catalog@1 (Pi contributor) and
// agent-invocation@0.1 (harness-router exec provider), respecting test-home isolation.
func RegisterSPIProviders(exePath, pluginVersion string, opts spi.RegisterOptions) ([]spi.RegisterResult, error) {
	catRes, err := harnesses.RegisterPiCatalog(pluginVersion, opts)
	if err != nil {
		return nil, err
	}
	invRes, err := spi.RegisterProvider(AgentInvocationDescriptor(exePath, pluginVersion), opts)
	if err != nil {
		return nil, err
	}
	return []spi.RegisterResult{catRes, invRes}, nil
}

// ServeStdio reads 1..N NDJSON WireRequestEnvelope lines and writes WireResponseEnvelope lines.
func (p *InvocationProvider) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		resp := p.handleLine(ctx, []byte(line))
		encoded, err := json.Marshal(resp)
		if err != nil {
			fallback := spi.WireResponseEnvelope[json.RawMessage]{
				SPI:             spi.Version,
				ID:              resp.ID,
				OK:              false,
				Provider:        agentInvocationProviderID,
				ContractVersion: agentInvocationContractVersion,
				Error:           &spi.WireError{Code: spi.ErrInternal, Message: err.Error()},
			}
			encoded, _ = json.Marshal(fallback)
		}
		if _, err := out.Write(append(encoded, '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (p *InvocationProvider) handleLine(ctx context.Context, raw []byte) spi.WireResponseEnvelope[json.RawMessage] {
	var req spi.WireRequestEnvelope[json.RawMessage]
	if err := json.Unmarshal(raw, &req); err != nil {
		return errorEnvelope("parse-error", &spi.WireError{Code: spi.ErrInvalidRequest, Message: err.Error()})
	}
	reqID := req.ID
	if reqID == "" {
		reqID = "req"
	}
	if req.SPI != "" && req.SPI != spi.Version {
		return errorEnvelope(reqID, &spi.WireError{Code: spi.ErrInvalidRequest, Message: "unsupported SPI version"})
	}
	if req.Op == "" {
		return errorEnvelope(reqID, &spi.WireError{Code: spi.ErrInvalidRequest, Message: "missing required wire envelope field \"op\""})
	}
	if req.Contract != "" && req.Contract != spi.ContractAgentInvocation {
		return errorEnvelope(reqID, &spi.WireError{
			Code:    spi.ErrInvalidRequest,
			Message: fmt.Sprintf("provider %q serves %s, not %q", agentInvocationProviderID, spi.ContractAgentInvocation, req.Contract),
		})
	}

	cwd := p.Cwd
	if req.Context.Workspace != "" {
		cwd = req.Context.Workspace
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	if req.Context.DeadlineMs < 0 {
		return errorEnvelope(reqID, &spi.WireError{Code: spi.ErrInvalidParams, Message: "invalid deadline"})
	}
	ctx, cancel := invocationContext(ctx, req.Context.DeadlineMs)
	defer cancel()
	result, wireErr := p.dispatch(ctx, cwd, req.Op, req.Params)
	if wireErr != nil {
		return errorEnvelope(reqID, wireErr)
	}
	return spi.WireResponseEnvelope[json.RawMessage]{
		SPI:             spi.Version,
		ID:              reqID,
		OK:              true,
		Provider:        agentInvocationProviderID,
		ContractVersion: agentInvocationContractVersion,
		Result:          &result,
	}
}

func errorEnvelope(id string, err *spi.WireError) spi.WireResponseEnvelope[json.RawMessage] {
	return spi.WireResponseEnvelope[json.RawMessage]{
		SPI:             spi.Version,
		ID:              id,
		OK:              false,
		Provider:        agentInvocationProviderID,
		ContractVersion: agentInvocationContractVersion,
		Error:           err,
	}
}

func (p *InvocationProvider) dispatch(ctx context.Context, cwd, op string, rawParams json.RawMessage) (json.RawMessage, *spi.WireError) {
	if len(rawParams) == 0 {
		rawParams = json.RawMessage("{}")
	}
	switch op {
	case "spi.ping":
		return marshalResult(spi.SpiPingResult{Pong: true})
	case "list-targets":
		var params spi.AgentInvocationListTargetsParams
		if err := operation.Decode(rawParams, &params); err != nil {
			return nil, &spi.WireError{Code: spi.ErrInvalidParams, Message: err.Error()}
		}
		res, err := p.Backend.ListTargets(ctx, cwd, params)
		if err != nil {
			return nil, toProviderError(err)
		}
		if res.Targets == nil {
			res.Targets = []spi.AgentTargetInfo{}
		}
		return marshalResult(res)
	case "invoke-turn":
		var params spi.AgentInvocationInvokeTurnParams
		if err := operation.Decode(rawParams, &params); err != nil {
			return nil, &spi.WireError{Code: spi.ErrInvalidParams, Message: err.Error()}
		}
		if strings.TrimSpace(params.Prompt) == "" {
			return nil, &spi.WireError{Code: spi.ErrInvalidParams, Message: "invoke-turn requires a non-empty prompt"}
		}
		targetCwd := cwd
		if params.Cwd != nil && strings.TrimSpace(*params.Cwd) != "" {
			targetCwd = *params.Cwd
		}
		res, err := p.Backend.InvokeTurn(ctx, targetCwd, params)
		if err != nil {
			return nil, toProviderError(err)
		}
		return marshalResult(res)
	case "fanout":
		var params spi.AgentInvocationFanoutParams
		if err := operation.Decode(rawParams, &params); err != nil {
			return nil, &spi.WireError{Code: spi.ErrInvalidParams, Message: err.Error()}
		}
		if len(params.Targets) == 0 || strings.TrimSpace(params.Prompt) == "" {
			return nil, &spi.WireError{Code: spi.ErrInvalidParams, Message: "fanout requires non-empty targets[] and prompt"}
		}
		targetCwd := cwd
		if strings.TrimSpace(params.Cwd) != "" {
			targetCwd = params.Cwd
		}
		res, err := p.Backend.Fanout(ctx, targetCwd, params)
		if err != nil {
			return nil, toProviderError(err)
		}
		if res.Results == nil {
			res.Results = []spi.AgentInvocationFanoutChildResult{}
		}
		return marshalResult(res)
	case "list-sessions":
		var params spi.AgentInvocationListSessionsParams
		if err := operation.Decode(rawParams, &params); err != nil {
			return nil, &spi.WireError{Code: spi.ErrInvalidParams, Message: err.Error()}
		}
		res, err := p.Backend.ListSessions(ctx, cwd, params)
		if err != nil {
			return nil, toProviderError(err)
		}
		if res.Sessions == nil {
			res.Sessions = []spi.AgentInvocationSessionInfo{}
		}
		return marshalResult(res)
	default:
		return nil, &spi.WireError{
			Code:    spi.ErrUnsupportedOp,
			Message: fmt.Sprintf("provider %q does not support op %q", agentInvocationProviderID, op),
		}
	}
}

func marshalResult[T any](v T) (json.RawMessage, *spi.WireError) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, &spi.WireError{Code: spi.ErrInternal, Message: err.Error()}
	}
	return b, nil
}

func toProviderError(err error) *spi.WireError {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &spi.WireError{Code: spi.ErrTimeout, Message: err.Error()}
	}
	var we *spi.WireError
	if errors.As(err, &we) {
		return we
	}
	if errors.Is(err, sessions.ErrInvalid) {
		return &spi.WireError{Code: spi.ErrInvalidParams, Message: err.Error()}
	}
	if errors.Is(err, sessions.ErrDenied) || errors.Is(err, sessions.ErrControl) {
		return &spi.WireError{Code: spi.ErrPermissionDenied, Message: err.Error()}
	}
	return &spi.WireError{Code: spi.ErrUnavailable, Message: err.Error(), Retryable: true}
}

type routerInvocationBackend struct {
	home    string
	prepare prepareInvocation
}

func (b *routerInvocationBackend) ListTargets(ctx context.Context, cwd string, params spi.AgentInvocationListTargetsParams) (spi.AgentInvocationListTargetsResult, error) {
	if err := config.LoadEnv(b.home); err != nil {
		return spi.AgentInvocationListTargetsResult{}, err
	}
	m := harnesses.New(b.home)
	defer m.Close()
	infos, err := m.List(ctx, cwd)
	if err != nil {
		return spi.AgentInvocationListTargetsResult{}, err
	}
	if ctx.Err() != nil {
		return spi.AgentInvocationListTargetsResult{}, ctx.Err()
	}
	configured := config.Token() != "" && checkReady(b.home) == nil
	if configured {
		rt, statusErr := service.Status(ctx, b.home)
		configured = invocationDaemonAvailable(rt, statusErr)
		if ctx.Err() != nil {
			return spi.AgentInvocationListTargetsResult{}, ctx.Err()
		}
	}
	targets := make([]spi.AgentTargetInfo, 0, len(infos))
	var defaultTarget *string
	for _, info := range infos {
		if params.Harness != nil && *params.Harness != "" && info.Kind != canonicalHarness(*params.Harness) && info.Target != *params.Harness {
			continue
		}
		status := "unavailable"
		switch {
		case info.Ready && configured && matchesHarness(info.Target, info.Kind):
			status = "ready"
		case info.Installed && matchesHarness(info.Target, info.Kind):
			status = "degraded"
		}
		if !params.IncludeUnavailable && status == "unavailable" {
			continue
		}
		if defaultTarget == nil && status == "ready" {
			t := info.Target
			defaultTarget = &t
		}
		caps := info.Features
		if caps == nil {
			caps = []string{}
		}
		targets = append(targets, spi.AgentTargetInfo{
			ID:           info.Target,
			Harness:      info.Kind,
			Status:       status,
			Name:         info.Target,
			Model:        info.Model,
			Capabilities: caps,
		})
	}
	return spi.AgentInvocationListTargetsResult{
		Targets:       targets,
		DefaultTarget: defaultTarget,
	}, nil
}

func (b *routerInvocationBackend) ListSessions(ctx context.Context, cwd string, params spi.AgentInvocationListSessionsParams) (spi.AgentInvocationListSessionsResult, error) {
	var rawSessions []sessions.Session
	if rt, err := b.runningDaemon(ctx); err == nil {
		data, callErr := remoteOperation(ctx, rt, cwd, operation.Call{Command: "session", Action: "list", Arguments: json.RawMessage("{}")})
		if callErr == nil {
			var resp sessions.Response
			if json.Unmarshal(data, &resp) == nil {
				rawSessions = resp.Sessions
			}
		}
	} else {
		// If no session ledger exists yet, return an empty list without mutating disk state.
		dbPath := filepath.Join(b.home, "sessions", "state.db")
		if _, statErr := os.Stat(dbPath); statErr == nil {
			mgr, openErr := sessions.Open(b.home, sessions.Options{})
			if openErr == nil {
				defer mgr.Close()
				if resp, doErr := mgr.Do(ctx, cwd, sessions.Request{Op: "list"}); doErr == nil {
					rawSessions = resp.Sessions
				}
			}
		}
	}

	out := make([]spi.AgentInvocationSessionInfo, 0, len(rawSessions))
	for _, s := range rawSessions {
		if params.Target != "" && s.Target != params.Target {
			continue
		}
		mappedStatus := mapSessionStatus(s.Status)
		if params.Status != "" && mappedStatus != params.Status {
			continue
		}
		out = append(out, spi.AgentInvocationSessionInfo{
			SessionID: s.ID,
			Target:    s.Target,
			Harness:   canonicalHarness(s.Target),
			Status:    mappedStatus,
			Cwd:       cwd,
			StartedAt: s.Created.UTC().Format(time.RFC3339),
		})
		if params.Limit > 0 && len(out) >= params.Limit {
			break
		}
	}
	return spi.AgentInvocationListSessionsResult{Sessions: out}, nil
}

func mapSessionStatus(status string) string {
	switch status {
	case "starting", "busy", "ready":
		return "active"
	case "idle", "detached":
		return "idle"
	case "stopped":
		return "completed"
	case "failed", "interrupted", "canceled":
		return "failed"
	default:
		return "unknown"
	}
}

// A free coordination port allows automatic startup. An incompatible
// daemon or another account occupying the port cannot serve this profile.
func invocationDaemonAvailable(rt service.Runtime, err error) bool {
	if err != nil {
		return errors.Is(err, syscall.ECONNREFUSED)
	}
	return rt.Version == version
}

func (b *routerInvocationBackend) runningDaemon(ctx context.Context) (service.Runtime, error) {
	if err := config.LoadEnv(b.home); err != nil {
		return service.Runtime{}, err
	}
	return service.Status(ctx, b.home)
}

func (b *routerInvocationBackend) ensureDaemon(ctx context.Context) (service.Runtime, error) {
	if err := config.LoadEnv(b.home); err != nil {
		return service.Runtime{}, err
	}
	if rt, err := service.Status(ctx, b.home); err == nil {
		return rt, nil
	}
	if err := checkReady(b.home); err != nil {
		return service.Runtime{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return service.Runtime{}, err
	}
	return service.Start(ctx, b.home, exe)
}

func runSPIProviderCLI(ctx context.Context, home string, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("spi-provider", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	contract := fs.String("contract", spi.ContractAgentInvocation, "SPI contract ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *contract != spi.ContractAgentInvocation {
		return fmt.Errorf("unsupported SPI provider contract %q", *contract)
	}
	cwd, _ := os.Getwd()
	provider := NewInvocationProvider(home, cwd)
	return provider.ServeStdio(ctx, in, out)
}

func runSPIRegisterCLI(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("spi-register", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	force := fs.Bool("force", false, "Register even when HARNESS_ROUTER_HOME is overridden")
	if err := fs.Parse(args); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	results, err := RegisterSPIProviders(exe, version, spi.RegisterOptions{Force: *force})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(results)
}
