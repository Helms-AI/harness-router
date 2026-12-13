package sessions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type scripted struct {
	mu     sync.Mutex
	opened []Spec
	calls  map[string]int
	run    func(context.Context, Spec, string, Hooks) (Completion, error)
}
type scriptConversation struct {
	d *scripted
	s Spec
}

func (d *scripted) Open(ctx context.Context, s Spec) (Conversation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.NativeID == "" {
		s.NativeID = identifier("native")
	}
	d.opened = append(d.opened, s)
	return &scriptConversation{d: d, s: s}, nil
}
func (c *scriptConversation) ID() string { return c.s.NativeID }
func (c *scriptConversation) Close()     {}
func (c *scriptConversation) Run(ctx context.Context, p string, h Hooks) (Completion, error) {
	c.d.mu.Lock()
	c.d.calls[c.s.Target.Kind]++
	c.d.mu.Unlock()
	return c.d.run(ctx, c.s, p, h)
}
func realDir(t *testing.T) string {
	t.Helper()
	s, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func basic(d *scripted) Options {
	return Options{Driver: d, Authorize: func(ctx context.Context, cwd, target, p string) error {
		if strings.Contains(p, "@private") {
			return errors.New("private")
		}
		return nil
	}, Resolve: func(ctx context.Context, cwd, target string) (Target, error) {
		if target == "absent" {
			return Target{}, ErrUnavailable
		}
		return Target{Kind: target}, nil
	}}
}
func openTest(t *testing.T, home string, o Options) *Manager {
	t.Helper()
	m, e := Open(home, o)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(m.Close)
	return m
}
func do(t *testing.T, m *Manager, cwd string, r Request) Response {
	t.Helper()
	o, e := m.Do(context.Background(), cwd, r)
	if e != nil {
		t.Fatalf("%s failed: %v", r.Op, e)
	}
	return o
}
func eventually(t *testing.T, fn func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if fn() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out waiting for native state")
}
func terminal(t *testing.T, m *Manager, cwd, id string) *Turn {
	t.Helper()
	var turn *Turn
	eventually(t, func() bool {
		x := do(t, m, cwd, Request{Op: "get", ID: id})
		turn = x.Turn
		return turn != nil && x.Done
	})
	return turn
}
func simpleRun(ctx context.Context, s Spec, p string, h Hooks) (Completion, error) {
	h.Emit("delta", "part ")
	h.Emit("delta", p)
	return Completion{Final: "part " + p, Model: "verified-model"}, nil
}

func TestFanoutReconnectLabelingControlAndPrivacy(t *testing.T) {
	cwd, other := realDir(t), realDir(t)
	d := &scripted{calls: map[string]int{}}
	d.run = func(ctx context.Context, s Spec, p string, h Hooks) (Completion, error) {
		h.Emit("delta", s.Target.Kind+" started")
		if s.Target.Kind == "codex" && p == "compare" {
			if !h.Approve(ctx, "Read repository files?") {
				return Completion{}, errors.New("declined")
			}
		}
		if s.Target.Kind == "claude" && p == "compare" {
			<-ctx.Done()
			return Completion{}, ctx.Err()
		}
		return Completion{Final: "answer " + p + " via " + s.Target.Kind, Model: s.Target.Kind + "-actual"}, nil
	}
	o := basic(d)
	var probes atomic.Int32
	resolve := o.Resolve
	o.Resolve = func(ctx context.Context, cwd, t string) (Target, error) { probes.Add(1); return resolve(ctx, cwd, t) }
	receipts := make(chan Outcome, 8)
	o.Outcome = func(e Outcome) { receipts <- e }
	m := openTest(t, realDir(t), o)
	f := Request{Op: "fanout", Targets: []string{"codex", "claude", "neon"}, Prompt: "compare", Key: "submission-1"}
	private := f
	private.Prompt = "@private"
	if _, err := m.Do(context.Background(), cwd, private); !errors.Is(err, ErrDenied) || probes.Load() != 0 {
		t.Fatalf("private dispatch reached a resolver: %v", err)
	}
	g := do(t, m, cwd, f).Group
	if len(g.Children) != 3 {
		t.Fatal(g)
	}
	if do(t, m, cwd, f).Group.ID != g.ID {
		t.Fatal("fanout duplicated")
	}
	conflict := f
	conflict.Prompt += " modified"
	if _, err := m.Do(context.Background(), cwd, conflict); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := m.Do(context.Background(), other, Request{Op: "results", ID: g.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	codex, claude := g.Children[0].SessionID, g.Children[1].SessionID
	var cursor uint64
	var approval string
	eventually(t, func() bool {
		r := do(t, m, cwd, Request{Op: "events", ID: g.ID, After: cursor, WaitMS: 10})
		for _, e := range r.Events {
			if e.Seq <= cursor || e.GroupID != g.ID || e.Target == "" {
				t.Fatal("invalid event", e)
			}
			cursor = e.Seq
			if e.Type == "approval" {
				approval = e.Approval
			}
		}
		return approval != ""
	})
	follow := do(t, m, cwd, Request{Op: "events", ID: g.ID, After: cursor})
	for _, e := range follow.Events {
		if e.Seq <= cursor {
			t.Fatal("replayed cursor twice")
		}
	}
	if _, err := m.Do(context.Background(), cwd, Request{Op: "approve", ID: codex, Approval: approval, Allow: true}); !errors.Is(err, ErrControl) {
		t.Fatal(err)
	}
	lease := do(t, m, cwd, Request{Op: "claim", ID: codex}).Controller
	if _, err := m.Do(context.Background(), cwd, Request{Op: "claim", ID: codex}); !errors.Is(err, ErrControl) {
		t.Fatal(err)
	}
	do(t, m, cwd, Request{Op: "approve", ID: codex, Controller: lease, Approval: approval, Allow: true})
	do(t, m, cwd, Request{Op: "interrupt", ID: claude})
	eventually(t, func() bool { return do(t, m, cwd, Request{Op: "results", ID: g.ID}).Done })
	g = do(t, m, cwd, Request{Op: "results", ID: g.ID}).Group
	for i, want := range []string{"completed", "canceled", "completed"} {
		if g.Children[i].Status != want {
			t.Fatalf("child %d: %+v", i, g.Children[i])
		}
	}
	if len(do(t, m, other, Request{Op: "list"}).Sessions) != 0 {
		t.Fatal("foreign session list")
	}
	original := g.Children[0].Final
	followup := do(t, m, cwd, Request{Op: "send", ID: codex, Controller: lease, Prompt: "next"}).Turn
	if got := terminal(t, m, cwd, followup.ID).Final; !strings.Contains(got, "next") {
		t.Fatal(got)
	}
	if got := do(t, m, cwd, Request{Op: "results", ID: g.ID}).Group.Children[0].Final; got != original {
		t.Fatal("follow-up mutated a fanout result")
	}
	var completed []Outcome
	for range 4 {
		select {
		case x := <-receipts:
			completed = append(completed, x)
		case <-time.After(time.Second):
			t.Fatal("missing outcome")
		}
	}
	if len(completed) != 4 || probes.Load() != 3 {
		t.Fatal(completed, probes.Load())
	}
}

func TestMissingTargetAndConcurrentIdempotency(t *testing.T) {
	cwd := realDir(t)
	d := &scripted{calls: map[string]int{}, run: simpleRun}
	m := openTest(t, realDir(t), basic(d))
	r := Request{Op: "fanout", Targets: []string{"codex", "absent", "neon"}, Prompt: "inspect", Key: "key"}
	const workers = 12
	ids := make(chan string, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			x, e := m.Do(context.Background(), cwd, r)
			if e != nil {
				t.Error(e)
				return
			}
			ids <- x.Group.ID
		}()
	}
	wg.Wait()
	close(ids)
	id := ""
	for x := range ids {
		if id != "" && id != x {
			t.Fatal("duplicate group")
		}
		id = x
	}
	eventually(t, func() bool { return do(t, m, cwd, Request{Op: "results", ID: id}).Done })
	g := do(t, m, cwd, Request{Op: "results", ID: id}).Group
	if g.Children[0].Status != "completed" || g.Children[1].Status != "failed" || g.Children[2].Status != "completed" {
		t.Fatal(g)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.calls["codex"] != 1 || d.calls["neon"] != 1 || d.calls["absent"] != 0 {
		t.Fatal(d.calls)
	}
}

func TestRecoveryResumesNativeIDAndDoesNotResubmit(t *testing.T) {
	cwd, home := realDir(t), realDir(t)
	entered := make(chan bool, 1)
	d := &scripted{calls: map[string]int{}, run: func(ctx context.Context, s Spec, p string, h Hooks) (Completion, error) {
		if p == "original" {
			h.Emit("delta", "private output")
			entered <- true
			<-ctx.Done()
			return Completion{}, ctx.Err()
		}
		return simpleRun(ctx, s, p, h)
	}}
	o := basic(d)
	m := openTest(t, home, o)
	s := do(t, m, cwd, Request{Op: "start", Target: "codex"}).Session
	req := Request{Op: "send", ID: s.ID, Prompt: "original", Key: "one"}
	first := do(t, m, cwd, req).Turn
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("turn did not start")
	}
	native := do(t, m, cwd, Request{Op: "get", ID: s.ID}).Session.NativeID
	m.Close()
	m = openTest(t, home, o)
	if previous := do(t, m, cwd, req).Turn; previous.ID != first.ID || previous.Status != "interrupted" || previous.OutputAvailable {
		t.Fatalf("%+v", previous)
	}
	replay := do(t, m, cwd, Request{Op: "events", ID: s.ID})
	if !replay.Gap || len(replay.Events) != 0 {
		t.Fatal(replay)
	}
	next := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: "continue with a new turn"}).Turn
	terminal(t, m, cwd, next.ID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.opened) != 2 || d.opened[1].NativeID != native || d.calls["codex"] != 2 {
		t.Fatal(d.opened, d.calls)
	}
}

func TestEncryptedOptInReplayAndRingGap(t *testing.T) {
	cwd, home := realDir(t), realDir(t)
	d := &scripted{calls: map[string]int{}, run: simpleRun}
	o := basic(d)
	o.RetainReplay = time.Hour
	o.ReplayLimit = 3
	m := openTest(t, home, o)
	s := do(t, m, cwd, Request{Op: "start", Target: "codex"}).Session
	prompt := "private-fixture-replay-a812ca"
	turn := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: prompt}).Turn
	terminal(t, m, cwd, turn.ID)
	before := do(t, m, cwd, Request{Op: "events", ID: s.ID})
	if len(before.Events) != 3 || !before.Gap {
		t.Fatal(before)
	}
	m.Close()
	files, _ := filepath.Glob(filepath.Join(home, "sessions", "ledger.sqlite*"))
	for _, p := range files {
		data, err := os.ReadFile(p)
		if err != nil || bytes.Contains(data, []byte(prompt)) {
			t.Fatal("raw transcript in ledger", p, err)
		}
	}
	m = openTest(t, home, o)
	out := do(t, m, cwd, Request{Op: "results", ID: turn.ID})
	if !out.Turn.OutputAvailable || out.Turn.Final != "part "+prompt {
		t.Fatal(out.Turn)
	}
	after := do(t, m, cwd, Request{Op: "events", ID: s.ID, After: before.Events[0].Seq})
	if len(after.Events) != 2 || after.Gap {
		t.Fatal(after)
	}
}

func TestExpiredReplayMarksGapImmediatelyAndAfterRestart(t *testing.T) {
	cwd, home := realDir(t), realDir(t)
	o := basic(&scripted{calls: map[string]int{}, run: simpleRun})
	o.RetainReplay = 80 * time.Millisecond
	m := openTest(t, home, o)
	g := do(t, m, cwd, Request{Op: "fanout", Targets: []string{"codex"}, Prompt: "expires", Key: "expiry"}).Group
	id := g.Children[0].ID
	if !terminal(t, m, cwd, id).OutputAvailable {
		t.Fatal("completed native output unavailable")
	}
	until := time.Now().Add(2 * time.Second)
	for do(t, m, cwd, Request{Op: "results", ID: g.ID}).Group.Children[0].OutputAvailable {
		if time.Now().After(until) {
			t.Fatal("group served expired plaintext")
		}
		time.Sleep(5 * time.Millisecond)
	}
	check := func(m *Manager) {
		t.Helper()
		if x := do(t, m, cwd, Request{Op: "get", ID: id}).Turn; x.OutputAvailable || x.Final != "" {
			t.Fatal("expired final exposed")
		}
		p := do(t, m, cwd, Request{Op: "events", ID: id})
		if len(p.Events) != 0 || !p.Gap || !p.Done {
			t.Fatal("expired journal window was not reported", p)
		}
	}
	// Event timestamps follow the final elapsed measurement by at most a
	// filesystem/database scheduling tick.
	eventually(t, func() bool { return len(do(t, m, cwd, Request{Op: "events", ID: id}).Events) == 0 })
	check(m)
	m.Close()
	check(openTest(t, home, o))
}

func TestIsolatedWorktreesIncludeWorkingCopyAndOwnDiff(t *testing.T) {
	ctx := context.Background()
	source := realDir(t)
	if _, err := git(ctx, source, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	write := func(p, body string) {
		if err := os.WriteFile(filepath.Join(source, p), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("tracked", "original\n")
	if _, err := git(ctx, source, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, source, "-c", "commit.gpgSign=false", "commit", "-m", "base"); err != nil {
		t.Fatal(err)
	}
	write("tracked", "uncommitted\n")
	write("new", "untracked\n")
	write(".gitignore", "private.tmp\n")
	write("private.tmp", "excluded")
	d := &scripted{calls: map[string]int{}, run: func(ctx context.Context, s Spec, p string, h Hooks) (Completion, error) {
		a, _ := os.ReadFile(filepath.Join(s.Directory, "tracked"))
		b, _ := os.ReadFile(filepath.Join(s.Directory, "new"))
		_, bad := os.Stat(filepath.Join(s.Directory, "private.tmp"))
		if string(a) != "uncommitted\n" || string(b) != "untracked\n" || !os.IsNotExist(bad) || s.Directory == s.Workspace {
			return Completion{}, errors.New("incorrect snapshot")
		}
		er := os.WriteFile(filepath.Join(s.Directory, "result"), []byte(s.Target.Kind+"\n"), 0600)
		return Completion{Final: s.Target.Kind}, er
	}}
	m := openTest(t, realDir(t), basic(d))
	g := do(t, m, source, Request{Op: "fanout", Targets: []string{"codex", "claude"}, Prompt: "edit", Mode: "isolated"}).Group
	eventually(t, func() bool { return do(t, m, source, Request{Op: "results", ID: g.ID}).Done })
	g = do(t, m, source, Request{Op: "results", ID: g.ID}).Group
	var dirs []string
	for _, child := range g.Children {
		if child.Status != "completed" || len(child.Artifacts) != 1 {
			t.Fatal(child)
		}
		dirs = append(dirs, child.Artifacts[0])
		diff := do(t, m, source, Request{Op: "diff", ID: child.ID})
		if !strings.Contains(diff.Diff, "+"+child.Target) {
			t.Fatal(diff.Diff)
		}
	}
	sort.Strings(dirs)
	if dirs[0] == dirs[1] {
		t.Fatal("shared writable worktree")
	}
	if _, err := os.Stat(filepath.Join(source, "result")); !os.IsNotExist(err) {
		t.Fatal("source changed")
	}
}

func TestControllerAndDispatchTicketCannotCrossDirectories(t *testing.T) {
	cwd := realDir(t)
	other := realDir(t)
	started := make(chan Spec, 1)
	d := &scripted{calls: map[string]int{}, run: func(ctx context.Context, s Spec, p string, h Hooks) (Completion, error) {
		started <- s
		<-ctx.Done()
		return Completion{}, ctx.Err()
	}}
	m := openTest(t, realDir(t), basic(d))
	s := do(t, m, cwd, Request{Op: "start", Target: "codex"}).Session
	turn := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: "my turn"}).Turn
	spec := <-started
	if m.ConsumeDispatch(other, "codex", "my turn", spec.DispatchToken) || m.ConsumeDispatch(cwd, "claude", "my turn", spec.DispatchToken) || m.ConsumeDispatch(cwd, "codex", "other", spec.DispatchToken) {
		t.Fatal("foreign ticket consumed")
	}
	if !m.ConsumeDispatch(cwd, "codex", "my turn", spec.DispatchToken) || m.ConsumeDispatch(cwd, "codex", "my turn", spec.DispatchToken) {
		t.Fatal("one-use ticket violated")
	}
	do(t, m, cwd, Request{Op: "stop", ID: s.ID})
	if terminal(t, m, cwd, turn.ID).Status != "canceled" {
		t.Fatal("not canceled")
	}
}

func TestQueuedOnboardingResumesExactlyOnceAndRechecksPolicy(t *testing.T) {
	for _, scenario := range []string{"ready", "denied", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			cwd := realDir(t)
			d := &scripted{calls: map[string]int{}, run: simpleRun}
			o := basic(d)
			var revoked atomic.Bool
			o.Authorize = func(ctx context.Context, cwd, target, prompt string) error {
				if revoked.Load() && target == "neon" {
					return ErrDenied
				}
				return nil
			}
			waiting := make(chan struct{})
			allow := make(chan struct{})
			var probes atomic.Int32
			o.Ensure = func(ctx context.Context, cwd, target string, install, signIn bool) (Target, error) {
				if !install || !signIn {
					t.Error("lost explicit onboarding permission")
				}
				if target == "neon" {
					probes.Add(1)
					close(waiting)
					select {
					case <-allow:
					case <-ctx.Done():
						return Target{}, ctx.Err()
					}
				}
				return Target{Kind: target}, nil
			}
			m := openTest(t, realDir(t), o)
			req := Request{Op: "fanout", Targets: []string{"codex", "neon"}, Prompt: "one authorized prompt", Key: "pending", InstallIfMissing: true, SignIn: true}
			g := do(t, m, cwd, req).Group
			<-waiting
			eventually(t, func() bool { return do(t, m, cwd, Request{Op: "get", ID: g.Children[0].ID}).Done })
			if do(t, m, cwd, req).Group.ID != g.ID {
				t.Fatal("queued submission duplicated")
			}
			switch scenario {
			case "denied":
				revoked.Store(true)
				close(allow)
			case "cancel":
				do(t, m, cwd, Request{Op: "interrupt", ID: g.Children[1].SessionID})
			case "ready":
				close(allow)
			}
			eventually(t, func() bool { return do(t, m, cwd, Request{Op: "results", ID: g.ID}).Done })
			last := do(t, m, cwd, Request{Op: "results", ID: g.ID}).Group.Children[1]
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.calls["codex"] != 1 || probes.Load() != 1 {
				t.Fatal(d.calls, probes.Load())
			}
			switch scenario {
			case "ready":
				if last.Status != "completed" || d.calls["neon"] != 1 {
					t.Fatal(last, d.calls)
				}
			case "denied":
				if last.Status != "failed" || d.calls["neon"] != 0 {
					t.Fatal(last, d.calls)
				}
			case "cancel":
				if last.Status != "canceled" || d.calls["neon"] != 0 {
					t.Fatal(last, d.calls)
				}
			}
		})
	}
}

func TestRetryTargetsOneFailedChildAndKeepsResultHistory(t *testing.T) {
	cwd, home := realDir(t), realDir(t)
	d := &scripted{calls: map[string]int{}, run: simpleRun}
	var missing atomic.Bool
	missing.Store(true)
	o := basic(d)
	o.Resolve = func(ctx context.Context, cwd, target string) (Target, error) {
		if target == "neon" && missing.Load() {
			return Target{}, ErrUnavailable
		}
		return Target{Kind: target}, nil
	}
	m := openTest(t, home, o)
	g := do(t, m, cwd, Request{Op: "fanout", Targets: []string{"codex", "neon"}, Prompt: "a comparative review"}).Group
	eventually(t, func() bool { return do(t, m, cwd, Request{Op: "results", ID: g.ID}).Done })
	first := g.Children[1].ID
	missing.Store(false)
	if _, err := m.Do(context.Background(), cwd, Request{Op: "retry", ID: first, Prompt: "a different intent"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	r := Request{Op: "retry", ID: first, Prompt: "a comparative review", Key: "retry-one"}
	rep := do(t, m, cwd, r).Turn
	if rep == nil || rep.RetryOf != first {
		t.Fatal(rep)
	}
	terminal(t, m, cwd, rep.ID)
	if duplicate := do(t, m, cwd, r); duplicate.Turn.ID != rep.ID {
		t.Fatal(duplicate)
	}
	res := do(t, m, cwd, Request{Op: "results", ID: g.ID}).Group
	if res.Status != "complete" || res.Children[1].ID != rep.ID || res.Children[0].ID != g.Children[0].ID {
		t.Fatal(res)
	}
	if prior := do(t, m, cwd, Request{Op: "get", ID: first}).Turn; prior.Status != "failed" {
		t.Fatal(prior)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.calls["codex"] != 1 || d.calls["neon"] != 1 {
		t.Fatal(d.calls)
	}
}

func TestResumeRejectsProfileRemapBeforeOpeningDriver(t *testing.T) {
	for _, changed := range []Target{{Kind: "claude"}, {Kind: "codex", ProfileDir: realDir(t)}} {
		t.Run(changed.Kind, func(t *testing.T) {
			cwd, home := realDir(t), realDir(t)
			driver := &scripted{calls: map[string]int{}, run: simpleRun}
			opts := basic(driver)
			m := openTest(t, home, opts)
			s := do(t, m, cwd, Request{Op: "start", Target: "codex"}).Session
			first := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: "first"}).Turn
			if terminal(t, m, cwd, first.ID).Status != "completed" {
				t.Fatal("first turn failed")
			}
			m.Close()
			opts.Resolve = func(context.Context, string, string) (Target, error) { return changed, nil }
			m = openTest(t, home, opts)
			next := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: "second"}).Turn
			got := terminal(t, m, cwd, next.ID)
			driver.mu.Lock()
			defer driver.mu.Unlock()
			if got.Status != "failed" || !strings.Contains(got.Error, "profile changed") || len(driver.opened) != 1 {
				t.Fatal(got, driver.opened)
			}
		})
	}
}

func TestDispatchChecksExpectedHarnessAndModel(t *testing.T) {
	cwd := realDir(t)
	driver := &scripted{calls: map[string]int{}, run: simpleRun}
	opts := basic(driver)
	opts.Resolve = func(context.Context, string, string) (Target, error) {
		return Target{Kind: "codex", Model: "model-a"}, nil
	}
	m := openTest(t, realDir(t), opts)
	for _, bad := range []Request{{ExpectedKind: "claude"}, {ExpectedModel: "model-b"}} {
		bad.Op, bad.Target = "start", "alias"
		id := do(t, m, cwd, bad).Session.ID
		eventually(t, func() bool { return do(t, m, cwd, Request{Op: "get", ID: id}).Session.Status == "failed" })
	}
	s := do(t, m, cwd, Request{Op: "start", Target: "alias", ExpectedKind: "codex", ExpectedModel: "model-a"}).Session
	eventually(t, func() bool { return do(t, m, cwd, Request{Op: "get", ID: s.ID}).Session.Status == "ready" })
	for _, bad := range []Request{{ExpectedKind: "claude"}, {ExpectedModel: "model-b"}} {
		bad.Op, bad.ID, bad.Prompt = "send", s.ID, "mismatch"
		if _, err := m.Do(context.Background(), cwd, bad); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("mismatched send returned %v", err)
		}
	}
	next := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: "valid", ExpectedKind: "codex", ExpectedModel: "model-a"}).Turn
	got := terminal(t, m, cwd, next.ID)
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if got.Status != "completed" || got.Model != "verified-model" || len(driver.opened) != 1 || driver.calls["codex"] != 1 {
		t.Fatal(got, driver.opened, driver.calls)
	}
}

func TestQueuedSendChecksExpectedHarness(t *testing.T) {
	cwd := realDir(t)
	driver := &scripted{calls: map[string]int{}, run: simpleRun}
	opts := basic(driver)
	release := make(chan struct{})
	opts.Resolve = func(ctx context.Context, _, _ string) (Target, error) {
		select {
		case <-ctx.Done():
			return Target{}, ctx.Err()
		case <-release:
			return Target{Kind: "codex"}, nil
		}
	}
	m := openTest(t, realDir(t), opts)
	s := do(t, m, cwd, Request{Op: "start", Target: "alias"}).Session
	next := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: "mismatch", ExpectedKind: "claude"}).Turn
	close(release)
	if got := terminal(t, m, cwd, next.ID); got.Status != "failed" || !strings.Contains(got.Error, "requested harness") {
		t.Fatal(got)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if len(driver.calls) != 0 {
		t.Fatal(driver.calls)
	}
}

func TestTurnReportsClippedNativeOutput(t *testing.T) {
	cwd := realDir(t)
	driver := &scripted{calls: map[string]int{}, run: func(_ context.Context, _ Spec, prompt string, _ Hooks) (Completion, error) {
		var out strings.Builder
		appendFinal(&out, strings.Repeat("a", maxFinal-1))
		appendFinal(&out, prompt)
		return Completion{Final: out.String()}, nil
	}}
	m := openTest(t, realDir(t), basic(driver))
	s := do(t, m, cwd, Request{Op: "start", Target: "codex"}).Session
	for _, prompt := range []string{"x", "xyz"} {
		next := do(t, m, cwd, Request{Op: "send", ID: s.ID, Prompt: prompt}).Turn
		got := terminal(t, m, cwd, next.ID)
		if got.Truncated != (len(prompt) > 1) || len(got.Final) != maxFinal || !strings.HasSuffix(got.Final, "x") {
			t.Fatalf("got truncated=%v length=%d", got.Truncated, len(got.Final))
		}
	}
}
