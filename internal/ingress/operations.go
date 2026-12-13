package ingress

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/harnesses"
	"github.com/ryanhelms/harness-router/internal/ir"
	"github.com/ryanhelms/harness-router/internal/kernel/broker"
	"github.com/ryanhelms/harness-router/internal/kernel/kernelslots"
	"github.com/ryanhelms/harness-router/internal/kernel/loader"
	"github.com/ryanhelms/harness-router/internal/kernel/slots"
	"github.com/ryanhelms/harness-router/internal/operation"
	"github.com/ryanhelms/harness-router/internal/router"
	"github.com/ryanhelms/harness-router/internal/sessions"
	"github.com/ryanhelms/harness-router/internal/telemetry"
	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/contract/operationv1"
)

type managedState struct {
	mu       sync.Mutex
	harness  *harnesses.Manager
	sessions *sessions.Manager
	closed   bool
}

func (m *managedState) close() {
	m.mu.Lock()
	m.closed = true
	h, s := m.harness, m.sessions
	m.mu.Unlock()
	if s != nil {
		s.Close()
	}
	if h != nil {
		h.Close()
	}
}
func (s *Server) nativeInventory() (*harnesses.Manager, error) {
	s.managed.mu.Lock()
	defer s.managed.mu.Unlock()
	if s.managed.closed {
		return nil, sessions.ErrClosed
	}
	if s.managed.harness == nil {
		s.managed.harness = harnesses.New(s.Home)
	}
	return s.managed.harness, nil
}
func (s *Server) authorizeNative(ctx context.Context, cwd, target, prompt string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c := s.Config.Load().ForWorkspace(cwd)
	if !c.SetupVerified() {
		return config.ErrSetupRequired
	}
	body, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": prompt}}})
	req, e := ir.Parse("chat", body, target, cwd, "")
	if e != nil {
		return sessions.ErrInvalid
	}
	d := router.PreviewRules(c, req)
	if d.Private || d.Destination == router.Block {
		return sessions.ErrDenied
	}
	return nil
}
func (s *Server) sessionManager() (*sessions.Manager, error) {
	h, e := s.nativeInventory()
	if e != nil {
		return nil, e
	}
	s.managed.mu.Lock()
	defer s.managed.mu.Unlock()
	if s.managed.closed {
		return nil, sessions.ErrClosed
	}
	if s.managed.sessions != nil {
		return s.managed.sessions, nil
	}
	var retention time.Duration
	if configured := os.Getenv("HARNESS_ROUTER_REPLAY_RETENTION"); configured != "" {
		retention, e = time.ParseDuration(configured)
		if e != nil || retention < 0 || retention > 24*time.Hour {
			return nil, errors.New("native transcript retention must be between zero and 24h")
		}
	}
	m, e := sessions.Open(s.Home, sessions.Options{
		RetainReplay: retention,
		Authorize:    s.authorizeNative,
		Resolve: func(ctx context.Context, cwd, target string) (sessions.Target, error) {
			info, err := h.Get(ctx, cwd, target)
			if err != nil {
				return sessions.Target{}, err
			}
			return readyTarget(info)
		},
		Ensure: func(ctx context.Context, cwd, target string, install, signIn bool) (sessions.Target, error) {
			info, err := h.Ensure(ctx, cwd, harnesses.Request{Target: target, Install: install, SignIn: signIn})
			if err != nil {
				return sessions.Target{}, err
			}
			return readyTarget(info)
		},
		Outcome: s.recordManagedOutcome,
	})
	if e == nil {
		s.managed.sessions = m
	}
	return m, e
}
func readyTarget(info harnesses.Info) (sessions.Target, error) {
	if !info.Ready {
		return sessions.Target{}, fmt.Errorf("%w: %s", sessions.ErrUnavailable, info.Next)
	}
	return sessions.Target{Kind: info.Kind, Executable: info.Executable, Model: info.Model, ProfileDir: info.ProfileDir}, nil
}

func traceKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte{0})
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}
func (s *Server) recordManagedOutcome(o sessions.Outcome) {
	n := telemetry.NativeOutcome{SessionID: o.SessionID, TurnID: o.TurnID, GroupID: o.GroupID, Status: o.Status, ElapsedMS: &o.ElapsedMS, Model: o.Model}
	if o.Usage != nil {
		n.InputTokens = o.Usage.InputTokens
		n.OutputTokens = o.Usage.OutputTokens
		n.CacheReadTokens = o.Usage.CacheReadTokens
		n.CacheWriteTokens = o.Usage.CacheWriteTokens
		n.ThinkingTokens = o.Usage.ThinkingTokens
	}
	status := http.StatusOK
	switch o.Status {
	case "failed", "unavailable", "interrupted", "canceled", "unknown", "blocked":
		status = 503
	}
	id := traceKey("managed", o.Workspace, o.Target, o.SessionID, o.TurnID)
	s.Log.Record(telemetry.Event{ID: id, Timestamp: time.Now().UTC(), Cwd: o.Workspace, Harness: o.Target, Destination: router.Provider, Stage: "A", Tier: router.Provider, Backend: o.Model, Status: status, Reason: "Managed native session", DurationMS: float64(o.ElapsedMS), Protocol: "native-session", Native: &n})
}
func (s *Server) managedOperation(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Cwd string `json:"cwd"`
		operation.Call
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, (1<<20)+4096))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || !operation.Known(q.Command, q.Action) {
		problem(w, 400, "unknown native operation or invalid request")
		return
	}
	ws, err := canonical(q.Cwd)
	if err != nil {
		problem(w, 400, "invalid workspace")
		return
	}
	var result any
	switch q.Command {
	case "harness":
		var p harnesses.Request
		err = operation.Decode(q.Arguments, &p)
		if err == nil {
			var h *harnesses.Manager
			h, err = s.nativeInventory()
			if err == nil {
				switch q.Action {
				case "operation", "cancel":
					result, err = h.GetOperation(ws.Cwd, p.ID, q.Action == "cancel")
				case "install", "login", "ensure":
					result, err = h.Start(ws.Cwd, q.Action, p)
				default:
					err = errors.New("use the local harness CLI for discovery and profiles")
				}
			}
		}
	case "session", "fanout":
		if q.Command == "fanout" && q.Action == "synthesize" {
			var a struct{ ID, Target, Prompt, Key string }
			if err = operation.Decode(q.Arguments, &a); err == nil {
				result, err = s.synthesizeFanout(r.Context(), ws.Cwd, a.ID, a.Target, a.Prompt, a.Key)
			}
			break
		}
		if q.Command == "fanout" && q.Action == "share" {
			err = errors.New("sharing executes through the local CLI")
			break
		}
		var p sessions.Request
		err = operation.Decode(q.Arguments, &p)
		if err == nil {
			if p.Op != "" {
				err = sessions.ErrInvalid
			} else {
				p.Op = q.Action
				if q.Command == "fanout" && p.Op == "run" {
					p.Op = "fanout"
				}
				var m *sessions.Manager
				m, err = s.sessionManager()
				if err == nil {
					result, err = m.Do(r.Context(), ws.Cwd, p)
				}
			}
		}
	case "stats", "jobs":
		result, err = s.observation(r.Context(), ws.Cwd, q.Call)
	}
	if err != nil {
		status := 400
		var failed *operation.Error
		switch {
		case errors.As(err, &failed):
			status = operation.Status(failed.Code)
		case errors.Is(err, config.ErrSetupRequired):
			status = 412
		case errors.Is(err, sessions.ErrNotFound), errors.Is(err, harnesses.ErrOperation):
			status = 404
		case errors.Is(err, sessions.ErrDenied), errors.Is(err, sessions.ErrControl):
			status = 403
		case errors.Is(err, sessions.ErrConflict):
			status = 409
		case errors.Is(err, sessions.ErrUnavailable), errors.Is(err, sessions.ErrClosed):
			status = 503
		}
		problem(w, status, err.Error())
		return
	}
	reply(w, 200, result)
}

// Operations maps each operation group a plugin serves to the plugin whose
// kernel.operation contribution serves it. Create it with SelectOperations.
type Operations struct {
	client *broker.Client
	groups map[string]string // group → plugin ID
}

// operationTimeout bounds one plugin operation call. The CLI waits 40 s
// for the whole request.
const operationTimeout = 30 * time.Second

// SelectOperations asks every kernel.operation contributor of a loaded
// registry which group it serves, as the kernel. A group has one server:
// a contribution to a group the kernel serves, to a group another plugin
// already serves, to a group operation does not reserve for that plugin,
// or with an action the group lacks fails, and so does a plugin with two
// groups. Disabled plugins contribute nothing.
func SelectOperations(l *loader.Loaded) (*Operations, error) {
	kernel, ok := l.Client(slots.Kernel)
	if !ok {
		return nil, errors.New("ingress: no kernel client")
	}
	o := &Operations{client: kernel, groups: map[string]string{}}
	served := map[string]bool{}
	for _, c := range l.Registry.Contributions(kernelslots.Operation) {
		if served[c.Plugin] {
			return nil, fmt.Errorf("ingress: %s contributes more than one operation group", c.Plugin)
		}
		served[c.Plugin] = true
		d, err := describeOperation(kernel, c.Plugin)
		if err != nil {
			return nil, err
		}
		group := string(d.Group)
		if operation.Builtin(group) {
			return nil, fmt.Errorf("ingress: %s contributes operation group %s, which the kernel serves", c.Plugin, group)
		}
		if other, ok := o.groups[group]; ok {
			return nil, fmt.Errorf("ingress: %s contributes operation group %s, which %s already serves", c.Plugin, group, other)
		}
		owner, ok := operation.Plugin(group)
		if !ok {
			return nil, fmt.Errorf("ingress: %s contributes operation group %s, which is not a known group", c.Plugin, group)
		}
		if owner != c.Plugin {
			return nil, fmt.Errorf("ingress: %s contributes operation group %s, which is reserved for %s", c.Plugin, group, owner)
		}
		for _, a := range d.Actions {
			if !operation.Known(group, string(a)) {
				return nil, fmt.Errorf("ingress: %s describes action %s, which operation group %s lacks", c.Plugin, a, group)
			}
		}
		o.groups[group] = c.Plugin
	}
	return o, nil
}

// describeOperation asks plugin's kernel.operation contribution for its
// group.
func describeOperation(kernel *broker.Client, plugin string) (operationv1.DescribeReply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), describeTimeout)
	defer cancel()
	r, err := kernel.CallPlugin(ctx, kernelslots.Operation, plugin, nil, sdk.Envelope{Method: "describe", Value: operationv1.DescribeRequest{}})
	if err == nil {
		err = r.Err
	}
	if err != nil {
		return operationv1.DescribeReply{}, fmt.Errorf("ingress: describe operations of %s: %w", plugin, err)
	}
	var d operationv1.DescribeReply
	switch v := r.Value.(type) {
	case operationv1.DescribeReply:
		d = v
	case *operationv1.DescribeReply:
		if v == nil {
			return d, fmt.Errorf("ingress: describe operations of %s: nil reply", plugin)
		}
		d = *v
	default:
		return d, fmt.Errorf("ingress: describe operations of %s returned %T", plugin, r.Value)
	}
	if err := d.Validate(); err != nil {
		return d, fmt.Errorf("ingress: describe operations of %s: %w", plugin, err)
	}
	return d, nil
}

// UseOperations makes s dispatch plugin-served operation groups to the
// plugins o selected. Without it, those groups answer 503: their plugin
// is disabled. Call it before s serves requests.
func (s *Server) UseOperations(o *Operations) { s.operations = o }

// call runs action of the plugin-served group in the workspace cwd, through
// kernel.operation, and returns the plugin's result. Every failure is an
// *operation.Error: the plugin's error code and message, invalid arguments,
// or unavailable when no plugin serves the group or the call failed.
//
// The call carries the workspace-path label, for cwd, and the prompt label,
// because an action's arguments may hold a prompt (jobs retry).
func (o *Operations) call(ctx context.Context, group, action, cwd string, raw json.RawMessage) (json.RawMessage, error) {
	var plugin string
	if o != nil {
		plugin = o.groups[group]
	}
	if plugin == "" {
		owner, _ := operation.Plugin(group)
		return nil, &operation.Error{Code: operation.Unavailable, Message: owner + " is disabled"}
	}
	var args map[string]json.RawMessage
	if err := operation.Decode(raw, &args); err != nil {
		return nil, &operation.Error{Code: operation.Invalid, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	env := sdk.Envelope{Method: "call", Value: operationv1.CallRequest{Action: operationv1.Name(action), Arguments: args, Cwd: cwd}}
	r, err := o.client.CallPlugin(ctx, kernelslots.Operation, plugin, []broker.Label{broker.WorkspacePath, broker.Prompt}, env)
	if err == nil {
		err = r.Err
	}
	unavailable := &operation.Error{Code: operation.Unavailable, Message: plugin + " could not run the operation"}
	if err != nil {
		return nil, unavailable
	}
	var reply operationv1.CallReply
	switch v := r.Value.(type) {
	case operationv1.CallReply:
		reply = v
	case *operationv1.CallReply:
		if v == nil {
			return nil, unavailable
		}
		reply = *v
	default:
		return nil, unavailable
	}
	if (len(reply.Result) > 0) == (reply.Error != nil) || reply.Validate() != nil {
		return nil, unavailable
	}
	if reply.Error != nil {
		message := string(reply.Error.Code)
		if reply.Error.Message != nil && *reply.Error.Message != "" {
			message = *reply.Error.Message
		}
		return nil, &operation.Error{Code: string(reply.Error.Code), Message: message}
	}
	return reply.Result, nil
}
