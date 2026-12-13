package sessions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// MaxPromptBytes bounds a single native turn, including synthesized fan-out inputs.
const MaxPromptBytes = 128 << 10
const maxFinal = 512 << 10
const maxReplayBytes = 2 << 20

var slug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$`)

type sessionState struct {
	dispatchToken, dispatchHash, driverKind string
	dispatchUsed                            bool
	openErr                                 error
	Session
	ProfileHash string `json:"profile_fingerprint,omitempty"`

	Workspace  string `json:"workspace"`
	NativeDir  string `json:"native_directory,omitempty"`
	FirstSeq   uint64 `json:"first_seq,omitempty"`
	LastSeq    uint64 `json:"last_seq,omitempty"`
	Lost       uint64 `json:"lost,omitempty"`
	events     []Event
	bytes      int
	controller string
	until      time.Time
	conv       Conversation
	ready      chan struct{}
	lifetime   context.CancelFunc
	stopTurn   context.CancelFunc
	lastActive time.Time
	approvals  map[string]chan bool
}

type turnState struct {
	PromptHash string `json:"input_fingerprint,omitempty"`
	Turn
	Workspace string    `json:"workspace"`
	Started   time.Time `json:"started"`
}
type groupState struct {
	ID, Workspace string
	Turns         []string
}
type intent struct{ Kind, ID, Hash string }
type Manager struct {
	mu             sync.Mutex
	opts           Options
	home           string
	db             *ledger
	base           context.Context
	cancel         context.CancelFunc
	work           sync.WaitGroup
	closed         bool
	next, reserved uint64
	sessions       map[string]*sessionState
	turns          map[string]*turnState
	groups         map[string]*groupState
	intents        map[string]intent
	changed        chan struct{}
	storageErr     error
}

func Open(home string, opts Options) (*Manager, error) {
	if !filepath.IsAbs(home) || opts.ReplayLimit < 0 || opts.ReplayLimit > 4096 {
		return nil, ErrInvalid
	}
	if opts.ReplayLimit == 0 {
		opts.ReplayLimit = 512
	}
	if opts.Driver == nil {
		opts.Driver = nativeDriver{}
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, err
	}
	db, err := openLedger(home, opts.RetainReplay)
	if err != nil {
		return nil, err
	}
	base, cancel := context.WithCancel(context.Background())
	m := &Manager{opts: opts, home: filepath.Join(home, "sessions"), db: db, base: base, cancel: cancel,
		sessions: map[string]*sessionState{}, turns: map[string]*turnState{}, groups: map[string]*groupState{}, intents: map[string]intent{}, changed: make(chan struct{})}
	if err = m.restore(); err != nil {
		cancel()
		db.db.Close()
		return nil, err
	}
	m.work.Add(1)
	go m.maintain()
	return m, nil
}

func (m *Manager) restore() error {
	rows, err := m.db.db.Query("SELECT kind,id,workspace,body FROM state")
	if err != nil {
		return err
	}
	var modified []record
	for rows.Next() {
		var kind, id, ws string
		var raw []byte
		if err = rows.Scan(&kind, &id, &ws, &raw); err != nil {
			break
		}
		switch kind {
		case "session":
			x := new(sessionState)
			err = json.Unmarshal(raw, x)
			if err != nil {
				break
			}
			x.Workspace = ws
			x.approvals = map[string]chan bool{}
			if x.Status == "starting" || x.Status == "busy" || x.Status == "ready" {
				x.Status = "detached"
				modified = append(modified, m.sessionRecord(x))
			}
			m.sessions[id] = x
		case "turn":
			x := new(turnState)
			err = json.Unmarshal(raw, x)
			if err != nil {
				break
			}
			x.Workspace = ws
			if active(x.Status) {
				x.Status = "interrupted"
				x.Error = "The supervisor restarted before native completion was confirmed"
				modified = append(modified, m.turnRecord(x))
			}
			m.turns[id] = x
		case "group":
			x := new(groupState)
			err = json.Unmarshal(raw, x)
			if err == nil {
				m.groups[id] = x
			}
		case "intent":
			var v intent
			err = json.Unmarshal(raw, &v)
			if err == nil {
				m.intents[id] = v
			}
		}
		if err != nil {
			break
		}
	}
	if e := rows.Err(); err == nil {
		err = e
	}
	rows.Close()
	if err != nil {
		return err
	}
	if len(modified) > 0 {
		if err = m.db.save(modified...); err != nil {
			return err
		}
	}
	end, err := m.db.reserve()
	if err != nil {
		return err
	}
	m.next, m.reserved = end-65536, end
	for _, s := range m.sessions {
		if m.db.crypt != nil {
			continue
		}
		s.Lost = max(s.Lost, s.LastSeq)
		if s.Status == "detached" {
			s.Lost = max(s.Lost, m.next)
		}
	}
	if m.db.crypt == nil {
		return nil
	}
	rows, err = m.db.db.Query("SELECT seq,sid,payload FROM replay WHERE expires > ? ORDER BY seq", time.Now().UnixNano())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq uint64
		var id string
		var enc []byte
		if err = rows.Scan(&seq, &id, &enc); err != nil {
			return err
		}
		s := m.sessions[id]
		if s == nil {
			continue
		}
		n := m.db.crypt.NonceSize()
		if len(enc) < n {
			return errors.New("invalid encrypted session event")
		}
		plain, err := m.db.crypt.Open(nil, enc[:n], enc[n:], []byte(fmt.Sprintf("%s/%d", id, seq)))
		if err != nil {
			return err
		}
		var ev Event
		if err = json.Unmarshal(plain, &ev); err != nil {
			return err
		}
		if len(s.events) == 0 && s.FirstSeq != 0 && ev.Seq > s.FirstSeq {
			s.Lost = max(s.Lost, ev.Seq-1)
		}
		m.buffer(s, ev)
		if ev.Type == "final" {
			if t := m.turns[ev.TurnID]; t != nil {
				t.Final = ev.Text
				t.OutputAvailable = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, s := range m.sessions {
		if len(s.events) == 0 {
			s.Lost = max(s.Lost, s.LastSeq)
		}
	}
	return nil
}

func (m *Manager) sessionRecord(s *sessionState) record {
	return record{"session", s.ID, s.Workspace, s}
}
func (m *Manager) turnRecord(t *turnState) record {
	x := *t
	x.Final = ""
	x.OutputAvailable = false
	return record{"turn", t.ID, t.Workspace, &x}
}
func (m *Manager) signal() { close(m.changed); m.changed = make(chan struct{}) }
func (m *Manager) write(rs ...record) error {
	if m.storageErr != nil {
		return m.storageErr
	}
	if err := m.db.save(rs...); err != nil {
		m.storageErr = errors.New("session state could not be persisted")
		m.signal()
		return m.storageErr
	}
	return nil
}
func active(status string) bool { return status == "queued" || status == "running" }
func (m *Manager) buffer(s *sessionState, e Event) {
	if s.FirstSeq == 0 {
		s.FirstSeq = e.Seq
	}
	s.events = append(s.events, e)
	s.bytes += len(e.Text) + 192
	for len(s.events) > m.opts.ReplayLimit || s.bytes > maxReplayBytes {
		old := s.events[0]
		s.events[0] = Event{}
		s.events = s.events[1:]
		s.Lost = max(s.Lost, old.Seq)
		s.bytes -= len(old.Text) + 192
	}
	s.LastSeq = max(s.LastSeq, e.Seq)
}
func (m *Manager) emit(s *sessionState, t *turnState, e Event) {
	if m.next == m.reserved {
		var err error
		m.reserved, err = m.db.reserve()
		if err != nil {
			m.storageErr = errors.New("session event sequence unavailable")
			m.signal()
			return
		}
	}
	m.next++
	e.Seq = m.next
	e.At = time.Now().UTC()
	e.SessionID = s.ID
	e.Target = s.Target
	if t != nil {
		e.TurnID = t.ID
		e.GroupID = t.GroupID
	}
	if len(e.Text) > maxFinal {
		e.Text = e.Text[:maxFinal]
	}
	m.buffer(s, e)
	if err := m.db.journal(e, m.opts.ReplayLimit); err != nil {
		m.storageErr = errors.New("encrypted session replay could not be persisted")
	}
	m.signal()
}

func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.cancel()
	m.signal()
	var cs []Conversation
	for _, s := range m.sessions {
		if s.lifetime != nil {
			s.lifetime()
		}
		if s.conv != nil {
			cs = append(cs, s.conv)
			s.conv = nil
		}
	}
	m.mu.Unlock()
	for _, c := range cs {
		c.Close()
	}
	m.work.Wait()
	m.db.db.Close()
}

func (m *Manager) replayTTL() time.Duration {
	if m.opts.RetainReplay > 0 {
		return m.opts.RetainReplay
	}
	return 30 * time.Minute
}

func (m *Manager) expireEvents(s *sessionState, now time.Time) {
	cutoff := now.Add(-m.replayTTL())
	for len(s.events) > 0 && !s.events[0].At.After(cutoff) {
		e := s.events[0]
		s.events[0] = Event{}
		s.events = s.events[1:]
		s.Lost = max(s.Lost, e.Seq)
		s.bytes -= len(e.Text) + 192
	}
}

func (m *Manager) expireOutput(t *turnState, now time.Time) {
	ended := t.Started.Add(time.Duration(t.ElapsedMS) * time.Millisecond)
	if t.OutputAvailable && !ended.After(now.Add(-m.replayTTL())) {
		t.Final = ""
		t.OutputAvailable = false
	}
}

func (m *Manager) maintain() {
	defer m.work.Done()
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-m.base.Done():
			return
		case now := <-tick.C:
			var idle []Conversation
			m.mu.Lock()
			for _, s := range m.sessions {
				if s.conv != nil && s.Status == "ready" && now.Sub(s.lastActive) > 15*time.Minute {
					idle = append(idle, s.conv)
					s.conv = nil
					s.lifetime()
					s.Status = "detached"
					_ = m.write(m.sessionRecord(s))
					m.emit(s, nil, Event{Type: "detached"})
				}
				m.expireEvents(s, now)
			}
			for _, t := range m.turns {
				m.expireOutput(t, now)
			}
			if m.opts.RetainReplay > 0 {
				_, _ = m.db.db.Exec("DELETE FROM replay WHERE expires<=?", now.UnixNano())
			}
			m.mu.Unlock()
			for _, c := range idle {
				c.Close()
			}
		}
	}
}

func (m *Manager) authorize(ctx context.Context, cwd, name, prompt string) error {
	if m.opts.Authorize == nil {
		return ErrDenied
	}
	if err := m.opts.Authorize(ctx, cwd, name, prompt); err != nil {
		return fmt.Errorf("%w: %w", ErrDenied, err)
	}
	return nil
}
func digest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}
func (m *Manager) fingerprint(parts ...string) string {
	mac := hmac.New(sha256.New, m.db.intentKey)
	encoded, _ := json.Marshal(parts)
	mac.Write(encoded)
	return hex.EncodeToString(mac.Sum(nil))
}
func (m *Manager) unique(ws string, r Request) (string, string) {
	if r.Key == "" {
		return "", ""
	}
	parts := []string{r.Op, r.ID, r.Target, strings.Join(r.Targets, "\x00"), r.Prompt, r.Mode, fmt.Sprint(r.InstallIfMissing), fmt.Sprint(r.SignIn)}
	if r.ExpectedKind != "" || r.ExpectedModel != "" {
		parts = append(parts, r.ExpectedKind, r.ExpectedModel)
	}
	return "intent_" + digest(ws, r.Key), m.fingerprint(parts...)
}
func controls(s *sessionState, token string) bool {
	if s.controller == "" || time.Now().After(s.until) {
		s.controller = ""
		return true
	}
	return token != "" && subtle.ConstantTimeCompare([]byte(s.controller), []byte(token)) == 1
}
func (m *Manager) lookup(ws, id string) (*sessionState, *groupState, *turnState) {
	if s := m.sessions[id]; s != nil && s.Workspace == ws {
		return s, nil, nil
	}
	if g := m.groups[id]; g != nil && g.Workspace == ws {
		return nil, g, nil
	}
	if t := m.turns[id]; t != nil && t.Workspace == ws {
		return nil, nil, t
	}
	return nil, nil, nil
}

func (m *Manager) groupView(g *groupState) *Group {
	out := &Group{ID: g.ID, Status: "complete"}
	now := time.Now()
	for _, id := range g.Turns {
		if t := m.turns[id]; t != nil {
			m.expireOutput(t, now)
			out.Children = append(out.Children, t.Turn)
			if active(t.Status) {
				out.Status = "running"
			}
		}
	}
	if out.Status != "running" {
		for _, t := range out.Children {
			if t.Status != "completed" {
				out.Status = "partial"
				break
			}
		}
	}
	return out
}

func (m *Manager) view(ws, id string) (Response, error) {
	s, g, t := m.lookup(ws, id)
	switch {
	case s != nil:
		x := s.Session
		return Response{Session: &x, Done: s.Status == "stopped"}, nil
	case g != nil:
		x := m.groupView(g)
		return Response{Group: x, Done: x.Status != "running"}, nil
	case t != nil:
		m.expireOutput(t, time.Now())
		x := t.Turn
		return Response{Turn: &x, Done: !active(x.Status)}, nil
	}
	return Response{}, ErrNotFound
}

func (m *Manager) Do(ctx context.Context, cwd string, r Request) (Response, error) {
	ws, err := workspaceID(cwd)
	if err != nil {
		return Response{}, err
	}
	if len(r.Prompt) > MaxPromptBytes || strings.IndexByte(r.Prompt, 0) >= 0 || len(r.Key) > 128 || strings.IndexByte(r.Key, 0) >= 0 || len(r.ID) > 128 || len(r.Controller) > 128 || len(r.Approval) > 128 {
		return Response{}, ErrInvalid
	}
	if (r.InstallIfMissing || r.SignIn) && r.Op != "start" && r.Op != "fanout" {
		return Response{}, ErrInvalid
	}
	if r.Op == "start" || r.Op == "fanout" || r.Op == "send" || r.Op == "retry" {
		return m.submit(ctx, cwd, ws, r)
	}
	if r.Op == "diff" {
		return m.diff(ctx, ws, r.ID)
	}
	if r.Op == "events" {
		return m.events(ctx, ws, r)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Response{}, ErrClosed
	}
	s, g, t := m.lookup(ws, r.ID)
	switch r.Op {
	case "list":
		var out []Session
		for _, s := range m.sessions {
			if s.Workspace == ws {
				out = append(out, s.Session)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
		return Response{Sessions: out}, nil
	case "get", "results":
		return m.view(ws, r.ID)
	case "claim":
		if s == nil {
			return Response{}, ErrNotFound
		}
		if !controls(s, r.Controller) {
			return Response{}, ErrControl
		}
		if s.controller == "" {
			s.controller = identifier("ctl")
		}
		s.until = time.Now().Add(10 * time.Minute)
		return Response{Controller: s.controller}, nil
	case "release":
		if s == nil {
			return Response{}, ErrNotFound
		}
		if !controls(s, r.Controller) {
			return Response{}, ErrControl
		}
		s.controller = ""
		return Response{}, nil
	case "approve":
		if s == nil {
			return Response{}, ErrNotFound
		}
		if !controls(s, r.Controller) || s.controller == "" {
			return Response{}, ErrControl
		}
		answer := s.approvals[r.Approval]
		if answer == nil {
			return Response{}, ErrNotFound
		}
		delete(s.approvals, r.Approval)
		answer <- r.Allow
		s.until = time.Now().Add(10 * time.Minute)
		return Response{}, nil
	case "interrupt", "stop":
		if t != nil {
			s = m.sessions[t.SessionID]
			if s.TurnID != t.ID || !active(t.Status) {
				return m.view(ws, t.ID)
			}
		}
		var targets []*sessionState
		if s != nil {
			targets = []*sessionState{s}
		} else if g != nil {
			for _, id := range g.Turns {
				t := m.turns[id]
				if active(t.Status) {
					targets = append(targets, m.sessions[t.SessionID])
				}
			}
		} else {
			return Response{}, ErrNotFound
		}
		for _, x := range targets {
			if !controls(x, r.Controller) {
				return Response{}, ErrControl
			}
		}
		for _, x := range targets {
			if x.stopTurn != nil {
				if x.Status == "starting" && x.lifetime != nil {
					x.lifetime()
				}
				x.stopTurn()
			}
			if r.Op == "stop" {
				if x.lifetime != nil {
					x.lifetime()
				}
				x.Status = "stopped"
				if x.conv != nil {
					c := x.conv
					x.conv = nil
					m.work.Add(1)
					go func() { defer m.work.Done(); c.Close() }()
				}
				m.emit(x, nil, Event{Type: "stopped"})
				if err := m.write(m.sessionRecord(x)); err != nil {
					return Response{}, err
				}
			}
		}
		return m.view(ws, r.ID)
	default:
		return Response{}, ErrInvalid
	}
}

func (m *Manager) events(ctx context.Context, ws string, r Request) (Response, error) {
	if r.Limit == 0 {
		r.Limit = 100
	}
	if r.Limit < 1 || r.Limit > 512 || r.WaitMS < 0 || r.WaitMS > 30000 {
		return Response{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.WaitMS)*time.Millisecond)
	defer cancel()
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return Response{}, ErrClosed
		}
		s, g, t := m.lookup(ws, r.ID)
		if s == nil && g == nil && t == nil {
			m.mu.Unlock()
			return Response{}, ErrNotFound
		}
		out := Response{Next: r.After}
		var owners []*sessionState
		switch {
		case s != nil:
			owners = []*sessionState{s}
			out.Done = s.Status == "stopped" || s.Status == "failed"
		case t != nil:
			owners = []*sessionState{m.sessions[t.SessionID]}
			out.Done = !active(t.Status)
		case g != nil:
			out.Done = true
			for _, id := range g.Turns {
				x := m.turns[id]
				owners = append(owners, m.sessions[x.SessionID])
				if active(x.Status) {
					out.Done = false
				}
			}
		}
		now := time.Now()
		for _, owner := range owners {
			m.expireEvents(owner, now)
			if owner.Lost > r.After {
				out.Gap = true
			}
			for _, e := range owner.events {
				if e.Seq > r.After && (t == nil || e.TurnID == t.ID) && (g == nil || e.GroupID == g.ID) {
					out.Events = append(out.Events, e)
				}
			}
		}
		sort.Slice(out.Events, func(i, j int) bool { return out.Events[i].Seq < out.Events[j].Seq })
		out.Events = out.Events[:min(len(out.Events), r.Limit)]
		if len(out.Events) > 0 {
			out.Next = out.Events[len(out.Events)-1].Seq
		}
		ch := m.changed
		m.mu.Unlock()
		if len(out.Events) > 0 || out.Done || out.Gap || r.WaitMS == 0 {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, nil
		case <-ch:
		}
	}
}

func validTargets(xs []string) bool {
	if len(xs) == 0 || len(xs) > 8 {
		return false
	}
	for i, x := range xs {
		if !slug.MatchString(x) || slices.Contains(xs[:i], x) {
			return false
		}
	}
	return true
}
