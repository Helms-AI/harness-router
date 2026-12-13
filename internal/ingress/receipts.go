package ingress

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/telemetry"
)

type NativeCompletion struct {
	Cwd          string   `json:"cwd"`
	Harness      string   `json:"harness"`
	RequestID    string   `json:"request_id,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Status       string   `json:"status,omitempty"`
	Model        string   `json:"model,omitempty"`
	ElapsedMS    *int64   `json:"elapsed_ms,omitempty"`
	InputTokens  *int64   `json:"input_tokens,omitempty"`
	OutputTokens *int64   `json:"output_tokens,omitempty"`
	CostUSD      *float64 `json:"cost_usd,omitempty"`
}

const handoffLifetime = 12 * time.Hour
const maxHandoffs = 4096

type pendingHandoff struct {
	trace               string
	at                  time.Time
	ambiguous, consumed bool
}
type handoffs struct {
	sync.Mutex
	bySession map[string]pendingHandoff
	byID      map[string]time.Time
}

func (s *Server) rememberHandoff(cwd string, t NativeTurn, now time.Time) string {
	id := config.Random()[:32]
	if t.RequestID != "" {
		id = traceKey("handoff", cwd, t.Harness, t.RequestID)
	}
	s.receipts.Lock()
	defer s.receipts.Unlock()
	h := &s.receipts
	if h.bySession == nil {
		h.bySession = map[string]pendingHandoff{}
		h.byID = map[string]time.Time{}
	}
	if len(h.byID) >= maxHandoffs {
		for k, at := range h.byID {
			if now.Sub(at) > handoffLifetime {
				delete(h.byID, k)
			}
		}
	}
	if len(h.byID) < maxHandoffs {
		if _, ok := h.byID[id]; !ok {
			h.byID[id] = now
		}
	}
	if t.SessionID == "" || len(t.SessionID) > 256 {
		return id
	}
	key := traceKey("session", cwd, t.Harness, t.SessionID)
	if len(h.bySession) >= maxHandoffs {
		for k, p := range h.bySession {
			if now.Sub(p.at) > handoffLifetime {
				delete(h.bySession, k)
			}
		}
	}
	old, ok := h.bySession[key]
	if old.trace == id && now.Sub(old.at) < handoffLifetime {
		return id
	}
	if ok || len(h.bySession) < maxHandoffs {
		ambiguous := ok && !old.consumed && now.Sub(old.at) < handoffLifetime
		h.bySession[key] = pendingHandoff{trace: id, at: now, ambiguous: ambiguous}
	}
	return id
}

var safeNativeModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$`)

func (s *Server) nativeComplete(w http.ResponseWriter, r *http.Request) {
	var n NativeCompletion
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if d.Decode(&n) != nil || d.Decode(new(any)) != io.EOF || len(n.RequestID) > 256 || len(n.SessionID) > 256 || !nativeHarness.MatchString(n.Harness) || n.Model != "" && !safeNativeModel.MatchString(n.Model) {
		problem(w, 400, "invalid native completion")
		return
	}
	switch n.Status {
	case "":
		n.Status = "completed"
	case "completed", "failed", "interrupted":
	default:
		problem(w, 400, "invalid native outcome")
		return
	}
	for _, v := range []*int64{n.ElapsedMS, n.InputTokens, n.OutputTokens} {
		if v != nil && (*v < 0 || *v > 1<<48) {
			problem(w, 400, "invalid native measurement")
			return
		}
	}
	if n.CostUSD != nil && (math.IsNaN(*n.CostUSD) || math.IsInf(*n.CostUSD, 0) || *n.CostUSD < 0) {
		problem(w, 400, "invalid native cost")
		return
	}
	ws, err := canonical(n.Cwd)
	if err != nil {
		problem(w, 400, "invalid workspace")
		return
	}
	id, key := "", ""
	var started time.Time
	if n.RequestID != "" {
		id = traceKey("handoff", ws.Cwd, n.Harness, n.RequestID)
	}
	if n.SessionID != "" {
		key = traceKey("session", ws.Cwd, n.Harness, n.SessionID)
	}
	s.receipts.Lock()
	if id != "" {
		started = s.receipts.byID[id]
	} else if p, ok := s.receipts.bySession[key]; ok && !p.ambiguous && time.Since(p.at) < handoffLifetime {
		id, started = p.trace, p.at
	}
	s.receipts.Unlock()
	if id != "" && (started.IsZero() || time.Since(started) > handoffLifetime) {
		var exists bool
		started, exists, err = s.Log.HandoffTime(r.Context(), ws.Cwd, n.Harness, id)
		if err != nil {
			problem(w, 503, "native receipt unavailable")
			return
		}
		if !exists {
			id = ""
		}
	}
	if id == "" {
		reply(w, 200, map[string]bool{"correlated": false})
		return
	}
	outcome := telemetry.NativeOutcome{Status: n.Status, Model: n.Model, ElapsedMS: n.ElapsedMS, InputTokens: n.InputTokens, OutputTokens: n.OutputTokens, CostUSD: n.CostUSD}
	if n.ElapsedMS != nil {
		outcome.ElapsedSource = "native"
	} else if elapsed := time.Since(started); elapsed >= 0 && elapsed <= handoffLifetime {
		ms := elapsed.Milliseconds()
		outcome.ElapsedMS = &ms
		outcome.ElapsedSource = "router_handoff_to_stop"
	}
	if err = s.Log.RecordReceipt(r.Context(), ws.Cwd, id, outcome); err != nil {
		problem(w, 503, "native receipt unavailable")
		return
	}
	if key != "" {
		s.receipts.Lock()
		p, ok := s.receipts.bySession[key]
		if ok && p.trace == id {
			p.consumed = true
			s.receipts.bySession[key] = p
		}
		s.receipts.Unlock()
	}
	reply(w, 200, map[string]bool{"correlated": true})
}
