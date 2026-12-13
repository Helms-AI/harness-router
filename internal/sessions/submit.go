package sessions

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (r Request) checkTarget(kind, model string) error {
	if r.ExpectedKind != "" && kind != r.ExpectedKind {
		return fmt.Errorf("%w: selected profile does not match requested harness", ErrUnavailable)
	}
	if r.ExpectedModel != "" && model != r.ExpectedModel {
		return fmt.Errorf("%w: selected profile does not match requested model", ErrUnavailable)
	}
	return nil
}

func (m *Manager) submit(ctx context.Context, cwd, ws string, r Request) (Response, error) {
	var targetNames []string
	isExisting := r.Op == "send" || r.Op == "retry"
	if isExisting {
		if r.Target != "" || len(r.Targets) > 0 || r.Mode != "" {
			return Response{}, ErrInvalid
		}
		m.mu.Lock()
		s, _, child := m.lookup(ws, r.ID)
		if r.Op == "retry" {
			if child == nil {
				s = nil
			} else {
				s = m.sessions[child.SessionID]
			}
		}
		if s != nil {
			targetNames = []string{s.Target}
		}
		m.mu.Unlock()
		if s == nil {
			return Response{}, ErrNotFound
		}
	} else {
		if r.ID != "" {
			return Response{}, ErrInvalid
		}
		if r.Mode == "" {
			r.Mode = "read-only"
		}
		if r.Mode != "read-only" && r.Mode != "isolated" {
			return Response{}, ErrInvalid
		}
		if r.Op == "start" {
			if len(r.Targets) > 0 || r.Prompt != "" {
				return Response{}, ErrInvalid
			}
			targetNames = []string{r.Target}
		} else {
			if r.Target != "" {
				return Response{}, ErrInvalid
			}
			targetNames = r.Targets
		}
	}
	if !validTargets(targetNames) || r.Op != "start" && strings.TrimSpace(r.Prompt) == "" {
		return Response{}, ErrInvalid
	}
	// Classify every target locally before resolving a binary or starting any child.
	for _, name := range targetNames {
		if err := m.authorize(ctx, cwd, name, r.Prompt); err != nil {
			return Response{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Response{}, ErrClosed
	}
	if m.storageErr != nil {
		return Response{}, m.storageErr
	}
	key, h := m.unique(ws, r)
	if prior, ok := m.intents[key]; ok {
		if prior.Hash != h {
			return Response{}, ErrConflict
		}
		return m.view(ws, prior.ID)
	}
	var ss []*sessionState
	var ts []*turnState
	var rs []record
	var group *groupState
	var id string
	var retryOf *turnState
	var replaceIndex int
	if isExisting {
		s, _, asked := m.lookup(ws, r.ID)
		if r.Op == "retry" {
			if asked == nil {
				return Response{}, ErrNotFound
			}
			if asked.Status != "failed" && asked.Status != "canceled" && asked.Status != "interrupted" {
				return Response{}, ErrConflict
			}
			if asked.PromptHash == "" || m.fingerprint(ws, r.Prompt) != asked.PromptHash {
				return Response{}, fmt.Errorf("%w: retry requires the original prompt", ErrInvalid)
			}
			s = m.sessions[asked.SessionID]
			if s.TurnID != asked.ID {
				return Response{}, ErrConflict
			}
			retryOf = asked
			if asked.GroupID != "" {
				old := m.groups[asked.GroupID]
				replaceIndex = slices.Index(old.Turns, asked.ID)
				if replaceIndex < 0 {
					return Response{}, ErrConflict
				}
				copyGroup := *old
				copyGroup.Turns = slices.Clone(old.Turns)
				group = &copyGroup
			}
		}
		if s == nil {
			return Response{}, ErrNotFound
		}
		if !controls(s, r.Controller) {
			return Response{}, ErrControl
		}
		if s.conv != nil {
			if err := r.checkTarget(s.driverKind, s.Model); err != nil {
				return Response{}, err
			}
		}
		if s.Status == "stopped" {
			return Response{}, ErrConflict
		}
		if prior := m.turns[s.TurnID]; prior != nil && active(prior.Status) {
			return Response{}, ErrConflict
		}
		if s.Status == "detached" && s.NativeID == "" && retryOf == nil {
			return Response{}, fmt.Errorf("%w: native conversation was never confirmed, start a new session", ErrConflict)
		}
		ss = []*sessionState{s}
	} else {
		live := 0
		for _, s := range m.sessions {
			if s.conv != nil || s.ready != nil {
				live++
			}
		}
		if live+len(targetNames) > 64 {
			return Response{}, fmt.Errorf("%w: native session limit reached", ErrConflict)
		}
		for _, name := range targetNames {
			s := &sessionState{Session: Session{ID: identifier("ses"), Target: name, Status: "starting", Mode: r.Mode, Created: time.Now().UTC()}, Workspace: ws, approvals: map[string]chan bool{}}
			ss = append(ss, s)
		}
		if r.Op == "fanout" {
			group = &groupState{ID: identifier("fan"), Workspace: ws}
			id = group.ID
		} else {
			id = ss[0].ID
		}
	}
	for _, s := range ss {
		if r.Op != "start" {
			t := &turnState{PromptHash: m.fingerprint(ws, r.Prompt), Turn: Turn{ID: identifier("turn"), SessionID: s.ID, Target: s.Target, Status: "queued"}, Workspace: ws, Started: time.Now().UTC()}
			if retryOf != nil {
				t.RetryOf = retryOf.ID
			}
			if group != nil {
				t.GroupID = group.ID
				if retryOf != nil {
					group.Turns[replaceIndex] = t.ID
				} else {
					group.Turns = append(group.Turns, t.ID)
				}
			}
			s.TurnID = t.ID
			ts = append(ts, t)
			rs = append(rs, m.turnRecord(t))
			if isExisting {
				id = t.ID
			}
		}
		rs = append(rs, m.sessionRecord(s))
	}
	if group != nil {
		rs = append(rs, record{"group", group.ID, ws, group})
	}
	in := intent{Kind: r.Op, ID: id, Hash: h}
	if key != "" {
		rs = append(rs, record{"intent", key, ws, in})
	}
	if err := m.write(rs...); err != nil {
		return Response{}, err
	}
	if group != nil {
		m.groups[group.ID] = group
	}
	if key != "" {
		m.intents[key] = in
	}
	for _, s := range ss {
		m.sessions[s.ID] = s
	}
	for _, t := range ts {
		m.turns[t.ID] = t
		m.emit(m.sessions[t.SessionID], t, Event{Type: "queued", Status: "queued"})
	}
	// A single snapshot is prepared for every writable child in a submission.
	var prepared <-chan snapshotResult
	if r.Mode == "isolated" || isExisting && ss[0].Mode == "isolated" && ss[0].NativeDir == "" && ss[0].ready == nil {
		ch := make(chan snapshotResult, 1)
		prepared = ch
		m.work.Add(1)
		go func() {
			defer m.work.Done()
			dir, err := makeSnapshot(m.base, m.home, cwd)
			ch <- snapshotResult{dir, err}
			close(ch)
		}()
	}
	// Fan the snapshot out through a shared immutable result, without blocking the daemon lock.
	snap := &snapshotGate{done: make(chan struct{})}
	if prepared == nil {
		close(snap.done)
	} else {
		m.work.Add(1)
		go func() { defer m.work.Done(); snap.result = <-prepared; close(snap.done) }()
	}
	for i, s := range ss {
		if s.conv == nil && s.ready == nil {
			m.openLocked(cwd, s, snap, r)
		}
		if r.Op != "start" {
			m.runLocked(cwd, s, ts[i], r)
		}
	}
	return m.view(ws, id)
}

type snapshotResult struct {
	dir string
	err error
}
type snapshotGate struct {
	result snapshotResult
	done   chan struct{}
}

func (m *Manager) openLocked(cwd string, s *sessionState, snap *snapshotGate, request Request) {
	ctx, cancel := context.WithCancel(m.base)
	s.lifetime = cancel
	ready := make(chan struct{})
	s.ready = ready
	s.Status = "starting"
	s.dispatchToken = identifier("dispatch")
	spec := Spec{RouterHome: filepath.Dir(m.home), Workspace: cwd, Directory: cwd, Mode: s.Mode, NativeID: s.NativeID, SessionID: s.ID, DispatchToken: s.dispatchToken}
	savedDir, savedProfile := s.NativeDir, s.ProfileHash
	name := s.Target
	m.work.Add(1)
	go func() {
		defer m.work.Done()
		var conv Conversation
		var err error
		select {
		case <-snap.done:
			err = snap.result.err
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err == nil && spec.Mode == "isolated" {
			if savedDir != "" {
				spec.Directory = savedDir
				if _, err = workspaceID(savedDir); err != nil {
					err = errors.New("isolated worktree is unavailable")
				}
			} else {
				spec.Directory, err = addWorktree(ctx, m.home, snap.result.dir, spec.SessionID)
			}
		}
		if err == nil {
			switch {
			case request.InstallIfMissing || request.SignIn:
				if m.opts.Ensure == nil {
					err = fmt.Errorf("%w: native onboarding unavailable", ErrUnavailable)
				} else {
					spec.Target, err = m.opts.Ensure(ctx, cwd, name, request.InstallIfMissing, request.SignIn)
				}
			case m.opts.Resolve != nil:
				probe, stop := context.WithTimeout(ctx, 45*time.Second)
				spec.Target, err = m.opts.Resolve(probe, cwd, name)
				stop()
			default:
				err = ErrUnavailable
			}
		}
		if err == nil {
			err = request.checkTarget(spec.Target.Kind, spec.Target.Model)
		}
		// A mutable alias may now point to another driver or account. Compare
		// before exposing the native ID or prompt to the resolved process.
		_, profile := nativeProfile(spec.Target)
		profileHash := m.fingerprint(spec.Target.Kind, profile)
		if err == nil && spec.NativeID != "" && savedProfile != "" && savedProfile != profileHash {
			err = fmt.Errorf("%w: native session profile changed", ErrUnavailable)
		}
		if err == nil {
			err = m.authorize(ctx, cwd, name, request.Prompt)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			conv, err = m.opts.Driver.Open(ctx, spec)
			if err == nil && (conv == nil || conv.ID() == "" || spec.NativeID != "" && conv.ID() != spec.NativeID) {
				err = fmt.Errorf("%w: native session identity was not confirmed", ErrUnavailable)
			}
		}
		m.mu.Lock()
		if s.ready == ready {
			s.ready = nil
		}
		if m.closed || s.Status == "stopped" || ctx.Err() != nil {
			if err == nil {
				err = context.Canceled
			}
		}
		s.openErr = err
		if err == nil {
			s.conv = conv
			s.driverKind = spec.Target.Kind
			s.ProfileHash = profileHash
			s.NativeID = conv.ID()
			s.Model = spec.Target.Model
			s.NativeDir = spec.Directory
			if spec.Mode == "isolated" {
				s.Worktree = spec.Directory
			}
			s.Error = ""
			s.Status = "ready"
			s.lastActive = time.Now()
			m.emit(s, nil, Event{Type: "ready", Status: s.Status})
		} else if s.Status != "stopped" {
			s.Status = "failed"
			s.Error = explain(err)
			m.emit(s, nil, Event{Type: "error", Text: s.Error, Status: s.Status})
		}
		if !m.closed {
			_ = m.write(m.sessionRecord(s))
		}
		close(ready)
		m.mu.Unlock()
		if err != nil {
			cancel()
			if conv != nil {
				conv.Close()
			}
		}
	}()
}
func explain(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "Native operation canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "Native operation timed out"
	case errors.Is(err, ErrUnavailable):
		return err.Error()
	case errors.Is(err, ErrDenied):
		return "Workspace policy denied native dispatch"
	case errors.Is(err, ErrConflict):
		return err.Error()
	default:
		return "Native operation failed: " + safeMessage(err.Error())
	}
}
func safeMessage(text string) string {
	// Native protocol failures must never embed stdout, stderr, or submitted content.
	if len(text) > 256 {
		text = text[:256]
	}
	return strings.Join(strings.Fields(text), " ")
}

func (m *Manager) runLocked(cwd string, s *sessionState, t *turnState, r Request) {
	prompt := r.Prompt
	ctx, cancel := context.WithCancel(m.base)
	s.stopTurn = cancel
	ready := s.ready
	m.work.Add(1)
	go func() {
		defer m.work.Done()
		defer cancel()
		if ready != nil {
			select {
			case <-ready:
			case <-ctx.Done():
			}
		}
		m.mu.Lock()
		conv := s.conv
		cause := s.openErr
		// A send may have queued while start was still resolving the profile.
		if conv != nil {
			if mismatch := r.checkTarget(s.driverKind, s.Model); mismatch != nil {
				conv, cause = nil, mismatch
			}
		}
		if !m.closed && ctx.Err() == nil && conv != nil {
			t.Status = "running"
			s.Status = "busy"
			s.dispatchHash = digest(prompt)
			s.dispatchUsed = false
			m.emit(s, t, Event{Type: "running", Status: t.Status})
			_ = m.write(m.turnRecord(t), m.sessionRecord(s))
		}
		m.mu.Unlock()
		var err error
		var result Completion
		if err = ctx.Err(); err == nil && conv == nil {
			err = cause
			if err == nil {
				err = ErrUnavailable
			}
		}
		if err == nil {
			err = m.authorize(ctx, cwd, s.Target, prompt)
		}
		if err == nil {
			result, err = conv.Run(ctx, prompt, Hooks{Emit: func(kind, text string) {
				if kind != "delta" && kind != "tool" && kind != "activity" {
					return
				}
				m.mu.Lock()
				defer m.mu.Unlock()
				if !m.closed && active(t.Status) && ctx.Err() == nil {
					m.emit(s, t, Event{Type: kind, Text: text})
				}
			}, Approve: func(call context.Context, desc string) bool { return m.approve(call, ctx, s, t, desc) }})
		}
		m.mu.Lock()
		s.stopTurn = nil
		s.dispatchHash = ""
		s.lastActive = time.Now()
		t.ElapsedMS = time.Since(t.Started).Milliseconds()
		if m.closed {
			// Preserve ambiguity across restart. A canceled client observer never takes this path.
			t.Status = "interrupted"
			t.Error = "The supervisor stopped before native completion was confirmed"
		} else if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			t.Status = "canceled"
			t.Error = "Turn canceled"
		} else if err != nil {
			t.Status = "failed"
			t.Error = explain(err)
		} else {
			t.Status = "completed"
			t.Final = result.Final
			if len(t.Final) > maxFinal {
				t.Final = t.Final[:maxFinal]
				t.Truncated = true
			}
			t.OutputAvailable = true
			t.Model = result.Model
			t.Usage = result.Usage
			if s.Mode == "isolated" && s.Worktree != "" {
				t.Artifacts = []string{s.Worktree}
			}
		}
		if s.Status != "stopped" && s.Status != "failed" {
			s.Status = "ready"
			if m.closed {
				s.Status = "detached"
			}
		}
		var drop Conversation
		if err != nil && conv != nil && s.conv != nil {
			drop = s.conv
			s.conv = nil
			if s.Status == "ready" {
				s.Status = "detached"
			}
			if s.lifetime != nil {
				s.lifetime()
			}
		}
		kind, txt := "final", t.Final
		if t.Status != "completed" {
			kind, txt = "error", t.Error
		}
		m.emit(s, t, Event{Type: kind, Text: txt, Status: t.Status})
		_ = m.write(m.turnRecord(t), m.sessionRecord(s))
		out := Outcome{Workspace: cwd, Target: t.Target, Model: t.Model, SessionID: s.ID, TurnID: t.ID, GroupID: t.GroupID, Status: t.Status, ElapsedMS: t.ElapsedMS, Usage: t.Usage}
		m.mu.Unlock()
		if drop != nil {
			drop.Close()
		}
		if cb := m.opts.Outcome; cb != nil {
			cb(out)
		}
	}()
}

func (m *Manager) approve(call, turn context.Context, s *sessionState, t *turnState, description string) bool {
	m.mu.Lock()
	if m.closed || !active(t.Status) {
		m.mu.Unlock()
		return false
	}
	id := identifier("approval")
	answer := make(chan bool, 1)
	s.approvals[id] = answer
	m.emit(s, t, Event{Type: "approval", Approval: id, Text: description})
	m.mu.Unlock()
	var ok bool
	select {
	case ok = <-answer:
	case <-call.Done():
	case <-turn.Done():
	case <-m.base.Done():
	}
	m.mu.Lock()
	delete(s.approvals, id)
	m.mu.Unlock()
	return ok
}

// ConsumeDispatch binds a managed child hook to the single already-authorized turn.
// Call the ordinary deterministic privacy check before using this acknowledgement.
func (m *Manager) ConsumeDispatch(cwd, target, prompt, token string) bool {
	if token == "" {
		return false
	}
	p, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		kind := target
		switch target {
		case "claude-code":
			kind = "claude"
		case "gemini-neon", "agy":
			kind = "antigravity"
		}
		if s.NativeDir != p || s.dispatchUsed || s.dispatchHash == "" || s.Target != target && s.driverKind != kind {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.dispatchToken)) == 1 && s.dispatchHash == digest(prompt) {
			s.dispatchUsed = true
			return true
		}
	}
	return false
}
