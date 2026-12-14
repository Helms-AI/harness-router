package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/harnesses"
	"github.com/Helms-AI/harness-router/internal/operation"
	"github.com/Helms-AI/harness-router/internal/service"
)

// OperationRequest describes a single non-interactive operation call.
type OperationRequest struct {
	Home       string
	Cwd        string
	Executable string
	Group      string
	Action     string
	Arguments  json.RawMessage
}

// CheckManagedSessionGuard enforces child-session restrictions when running
// inside a managed native harness session.
func CheckManagedSessionGuard(group, action string) error {
	if os.Getenv("HARNESS_ROUTER_MANAGED_SESSION") != "" && (group == "harness" && action != "list" && action != "doctor" || group == "session" && action != "list" && action != "get" && action != "events" && action != "diff" || group == "fanout" && action != "events" && action != "results") {
		return errors.New("a managed native child cannot dispatch another session or alter onboarding")
	}
	return nil
}

// RemoteOperation forwards an operation call to the running router daemon's
// /_router/operate HTTP endpoint.
func RemoteOperation(ctx context.Context, rt service.Runtime, cwd string, q operation.Call) (json.RawMessage, error) {
	b, err := json.Marshal(struct {
		Cwd string `json:"cwd"`
		operation.Call
	}{cwd, q})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(rt.Port)+"/_router/operate", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+config.Token())
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not reach the workspace router")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(data) > 4<<20 || !json.Valid(data) {
		return nil, errors.New("invalid response from native operation service")
	}
	if resp.StatusCode/100 != 2 {
		var failure struct{ Error struct{ Message string } }
		_ = json.Unmarshal(data, &failure)
		if failure.Error.Message != "" {
			return nil, errors.New(failure.Error.Message)
		}
		return nil, fmt.Errorf("router operation returned HTTP %d", resp.StatusCode)
	}
	return bytes.TrimSpace(data), nil
}

// EnsureDaemon loads the router environment and ensures the background daemon
// is running for the requested group and action.
func EnsureDaemon(ctx context.Context, home, exe, group, action string) (service.Runtime, error) {
	if err := loadEnvLocked(home); err != nil {
		return service.Runtime{}, errors.New("could not load router environment")
	}
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return service.Runtime{}, err
		}
	}
	rt, err := service.Status(ctx, home)
	if err != nil {
		if group == "harness" && (action == "install" || action == "ensure" || action == "login") {
			err = config.PrepareDashboard(home, func() error { return EnsureRouterToken(home) })
		} else {
			err = CheckReady(home)
		}
		if err != nil {
			return service.Runtime{}, err
		}
		rt, err = service.Start(ctx, home, exe)
		if err != nil {
			return service.Runtime{}, err
		}
	}
	return rt, nil
}

// RunOperation executes a single harness, session, fanout, stats, or jobs
// operation in-process and writes its JSON result to out.
func RunOperation(ctx context.Context, req OperationRequest, out io.Writer) error {
	if !operation.Known(req.Group, req.Action) {
		return errors.New("unsupported operation")
	}
	if err := CheckManagedSessionGuard(req.Group, req.Action); err != nil {
		return err
	}
	resolvedCwd, err := resolveCwd(req.Cwd)
	if err != nil {
		return errors.New("could not identify the current workspace")
	}
	raw := req.Arguments
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	encode := json.NewEncoder(out).Encode
	if req.Group == "harness" {
		var q harnesses.Request
		if err = operation.Decode(raw, &q); err != nil {
			return err
		}
		m := harnesses.New(req.Home)
		defer m.Close()
		switch req.Action {
		case "list":
			h, err := m.List(ctx, resolvedCwd)
			if err != nil {
				return err
			}
			return encode(map[string]any{"harnesses": h})
		case "doctor":
			h, err := m.Get(ctx, resolvedCwd, q.Target)
			if err != nil {
				return err
			}
			return encode(h)
		case "profiles":
			v, err := m.Profiles(resolvedCwd, q.Scope)
			if err != nil {
				return err
			}
			return encode(v)
		case "set-profile", "reset-profile":
			if req.Action == "set-profile" && q.Profile == nil || req.Action == "reset-profile" && q.Profile != nil {
				return errors.New("provide a profile for set-profile or omit it for reset-profile")
			}
			v, err := m.SetProfile(ctx, resolvedCwd, q.Scope, q.Revision, q.Target, q.Profile)
			if err != nil {
				return err
			}
			return encode(v)
		}
	}
	rt, err := EnsureDaemon(ctx, req.Home, req.Executable, req.Group, req.Action)
	if err != nil {
		return err
	}
	call := func(ctx context.Context, action string, f map[string]any) (json.RawMessage, error) {
		b, err := json.Marshal(f)
		if err != nil {
			return nil, err
		}
		return RemoteOperation(ctx, rt, resolvedCwd, operation.Call{Command: req.Group, Action: action, Arguments: b})
	}
	if req.Group == "fanout" && req.Action == "share" {
		value, err := ShareFanout(ctx, req.Home, resolvedCwd, raw, call)
		if err != nil {
			return err
		}
		return encode(value)
	}
	result, err := RemoteOperation(ctx, rt, resolvedCwd, operation.Call{Command: req.Group, Action: req.Action, Arguments: raw})
	if err != nil {
		return err
	}
	return encode(result)
}
