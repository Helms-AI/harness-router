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
	"github.com/ryanhelms/harness-router/internal/media"
	"github.com/ryanhelms/harness-router/internal/operation"
	"github.com/ryanhelms/harness-router/internal/router"
	"github.com/ryanhelms/harness-router/internal/sessions"
	"github.com/ryanhelms/harness-router/internal/telemetry"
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
		switch {
		case errors.Is(err, config.ErrSetupRequired):
			status = 412
		case errors.Is(err, sessions.ErrNotFound), errors.Is(err, harnesses.ErrOperation), errors.Is(err, media.ErrNotFound):
			status = 404
		case errors.Is(err, sessions.ErrDenied), errors.Is(err, sessions.ErrControl):
			status = 403
		case errors.Is(err, media.ErrQueueFull):
			status = 429
		case errors.Is(err, sessions.ErrConflict), errors.Is(err, media.ErrConflict):
			status = 409
		case errors.Is(err, sessions.ErrUnavailable), errors.Is(err, sessions.ErrClosed), errors.Is(err, media.ErrUnavailable):
			status = 503
		}
		problem(w, status, err.Error())
		return
	}
	reply(w, 200, result)
}
