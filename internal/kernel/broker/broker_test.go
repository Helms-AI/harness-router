package broker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ryanhelms/harness-router/internal/kernel/slots"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// setup builds a registry the way the loader would: add plugins, declare
// slots, contribute handlers, resolve.
type setup struct {
	t *testing.T
	r *slots.Registry
}

func newSetup(t *testing.T, plugins ...slots.Plugin) *setup {
	t.Helper()
	r := slots.New()
	for _, p := range plugins {
		if err := r.AddPlugin(p); err != nil {
			t.Fatalf("AddPlugin(%s): %v", p.ID, err)
		}
	}
	return &setup{t: t, r: r}
}

func (s *setup) declare(owner string, spec slots.SlotSpec) *setup {
	s.t.Helper()
	if spec.MinTier == 0 {
		spec.MinTier = slots.ThirdParty
	}
	if err := slots.Declare[Handler](s.r, owner, spec); err != nil {
		s.t.Fatalf("Declare(%s): %v", spec.ID, err)
	}
	return s
}

func (s *setup) contribute(plugin, slotID string, order int, h Handler) *setup {
	s.t.Helper()
	if err := s.r.Contribute(plugin, slotID, order, h); err != nil {
		s.t.Fatalf("Contribute(%s → %s): %v", plugin, slotID, err)
	}
	return s
}

func (s *setup) broker() *Broker {
	s.t.Helper()
	if _, err := s.r.Resolve(nil); err != nil {
		s.t.Fatalf("Resolve: %v", err)
	}
	return New(s.r, nil)
}

// calls records which plugins' handlers ran.
type calls struct {
	mu  sync.Mutex
	ran []string
}

func (c *calls) handler(plugin string, reply any) Handler {
	return func(context.Context, any) (any, error) {
		c.mu.Lock()
		c.ran = append(c.ran, plugin)
		c.mu.Unlock()
		return reply, nil
	}
}

func (c *calls) did(plugin string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.ran {
		if p == plugin {
			return true
		}
	}
	return false
}

func replyOf(t *testing.T, replies []Reply, plugin string) Reply {
	t.Helper()
	for _, r := range replies {
		if r.Plugin == plugin {
			return r
		}
	}
	t.Fatalf("no reply from %s in %+v", plugin, replies)
	return Reply{}
}

func TestPrivateCallRefusedWithoutGrantOrLocalVerified(t *testing.T) {
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "nogrant", Tier: slots.Private, Grants: []Grant{PromptRead}, Locality: LocalVerified},
		slots.Plugin{ID: "network", Tier: slots.Private, Grants: []Grant{PromptRead, PromptPrivate}, Locality: Network},
		slots.Plugin{ID: "local", Tier: slots.Private, Grants: []Grant{PromptRead, PromptPrivate}, Locality: LocalVerified},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("nogrant", "kernel.voter", 1, c.handler("nogrant", "a")).
		contribute("network", "kernel.voter", 2, c.handler("network", "b")).
		contribute("local", "kernel.voter", 3, c.handler("local", "c")).
		broker()

	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", []Label{Private}, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	for _, p := range []string{"nogrant", "network"} {
		if r := replyOf(t, replies, p); !errors.Is(r.Err, ErrLabelDenied) || r.Value != nil {
			t.Errorf("%s: got %+v, want ErrLabelDenied and no value", p, r)
		}
		if c.did(p) {
			t.Errorf("%s: handler ran; private data was delivered", p)
		}
	}
	if r := replyOf(t, replies, "local"); r.Err != nil || r.Value != "c" {
		t.Errorf("local: got %+v, want value c", r)
	}
}

// TestThirdPartyNeverPrivateBroker adds plugins straight to the registry,
// past the loader's gate: the broker alone must refuse private data to the
// third-party tier, whatever its grants and locality.
func TestThirdPartyNeverPrivateBroker(t *testing.T) {
	all := []Grant{PromptRead, PromptPrivate, WorkspaceRead}

	t.Run("contributor", func(t *testing.T) {
		var c calls
		b := newSetup(t,
			slots.Plugin{ID: "third", Tier: slots.ThirdParty, Grants: all, Locality: LocalVerified},
			slots.Plugin{ID: "trusted", Tier: slots.Private, Grants: all, Locality: LocalVerified},
		).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
			contribute("third", "kernel.voter", 1, c.handler("third", "a")).
			contribute("trusted", "kernel.voter", 2, c.handler("trusted", "b")).
			broker()

		replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", []Label{Private}, "req")
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if r := replyOf(t, replies, "third"); !errors.Is(r.Err, ErrLabelDenied) || r.Value != nil {
			t.Errorf("third: got %+v, want ErrLabelDenied and no value", r)
		}
		r, err := b.CallPlugin(context.Background(), slots.Kernel, "kernel.voter", "third", []Label{Private}, "req")
		if err != nil || !errors.Is(r.Err, ErrLabelDenied) || r.Value != nil {
			t.Errorf("CallPlugin third: got %+v, %v; want ErrLabelDenied and no value", r, err)
		}
		if c.did("third") {
			t.Error("third: handler ran; private data reached the third-party tier")
		}
		// A private-tier plugin with the same grants and locality still
		// receives private data.
		if r := replyOf(t, replies, "trusted"); r.Err != nil || r.Value != "b" {
			t.Errorf("trusted: got %+v, want value b", r)
		}
	})

	t.Run("caller", func(t *testing.T) {
		var c calls
		b := newSetup(t,
			slots.Plugin{ID: "third", Tier: slots.ThirdParty, Grants: all, Locality: LocalVerified},
			slots.Plugin{ID: "trusted", Tier: slots.Private, Grants: all, Locality: LocalVerified, Requires: []string{"third"}},
		).declare("third", slots.SlotSpec{ID: "third.open", Openness: slots.Extend}).
			declare("third", slots.SlotSpec{ID: "third.private", Openness: slots.Extend, Labels: []Label{Private}}).
			contribute("trusted", "third.open", 1, c.handler("trusted", "a")).
			contribute("trusted", "third.private", 1, c.handler("trusted", "b")).
			broker()

		// The caller passes private itself, or the slot declares it.
		for _, tc := range []struct {
			slot   string
			labels []Label
		}{
			{"third.open", []Label{Private}},
			{"third.private", nil},
		} {
			if replies, err := b.Call(context.Background(), "third", tc.slot, tc.labels, "req"); !errors.Is(err, ErrLabelDenied) || replies != nil {
				t.Errorf("Call %s: got %+v, %v; want ErrLabelDenied", tc.slot, replies, err)
			}
			if r, err := b.CallPlugin(context.Background(), "third", tc.slot, "trusted", tc.labels, "req"); !errors.Is(err, ErrLabelDenied) || r.Value != nil {
				t.Errorf("CallPlugin %s: got %+v, %v; want ErrLabelDenied", tc.slot, r, err)
			}
		}
		if c.did("trusted") {
			t.Error("trusted: handler ran for a private call from the third-party tier")
		}
	})
}

func TestPromptCallRefusedWithoutPromptRead(t *testing.T) {
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "blind", Tier: slots.ThirdParty, Locality: LocalVerified},
		slots.Plugin{ID: "reader", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend, Labels: []Label{Prompt}}).
		contribute("blind", "kernel.voter", 1, c.handler("blind", "a")).
		contribute("reader", "kernel.voter", 2, c.handler("reader", "b")).
		broker()

	// The slot declares prompt; a caller that omits it still gets it checked.
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", nil, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r := replyOf(t, replies, "blind"); !errors.Is(r.Err, ErrLabelDenied) {
		t.Errorf("blind: got %+v, want ErrLabelDenied", r)
	}
	if c.did("blind") {
		t.Error("blind: handler ran; prompt was delivered")
	}
	if r := replyOf(t, replies, "reader"); r.Err != nil || r.Value != "b" {
		t.Errorf("reader: got %+v, want value b", r)
	}
}

func TestUnknownLabelIsDenied(t *testing.T) {
	var c calls
	all := []Grant{PromptRead, PromptPrivate, "workspace.path", "workspace-path"}
	b := newSetup(t,
		slots.Plugin{ID: "p", Tier: slots.ThirdParty, Grants: all, Locality: LocalVerified},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("p", "kernel.voter", 1, c.handler("p", "a")).
		broker()

	for _, l := range []Label{WorkspacePath, "made-up"} {
		replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", []Label{l}, "req")
		if err != nil {
			t.Fatalf("%s: Call: %v", l, err)
		}
		if r := replyOf(t, replies, "p"); !errors.Is(r.Err, ErrLabelDenied) {
			t.Errorf("%s: got %+v, want ErrLabelDenied", l, r)
		}
	}
	if c.did("p") {
		t.Error("handler ran for a label no grant covers")
	}
}

func TestKernelContributionHoldsEveryLabel(t *testing.T) {
	var c calls
	b := newSetup(t).
		declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Sealed, MinTier: slots.Internal}).
		contribute(slots.Kernel, "kernel.voter", 1, c.handler(slots.Kernel, "k")).
		broker()
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", []Label{Prompt, Private}, "req")
	if err != nil || len(replies) != 1 || replies[0].Err != nil || replies[0].Value != "k" {
		t.Fatalf("got %+v, %v; want one reply k", replies, err)
	}
}

func TestNestedCallGetsCallersRemainingDeadline(t *testing.T) {
	var inner time.Time
	var innerOK bool
	s := newSetup(t,
		slots.Plugin{ID: "images", Tier: slots.Private, Locality: LocalVerified},
		slots.Plugin{ID: "ming", Tier: slots.Private, Locality: LocalVerified, Requires: []string{"images"}},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.generate", Openness: slots.Extend}).
		declare("images", slots.SlotSpec{ID: "images.worker", Openness: slots.Extend})
	var b *Broker
	s.contribute("images", "kernel.generate", 1, func(ctx context.Context, req any) (any, error) {
		replies, err := b.Call(ctx, "images", "images.worker", nil, req)
		if err != nil {
			return nil, err
		}
		return replies[0].Value, replies[0].Err
	})
	s.contribute("ming", "images.worker", 1, func(ctx context.Context, _ any) (any, error) {
		inner, innerOK = ctx.Deadline()
		return "png", nil
	})
	b = s.broker()

	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	replies, err := b.Call(ctx, slots.Kernel, "kernel.generate", nil, "req")
	if err != nil || replies[0].Err != nil || replies[0].Value != "png" {
		t.Fatalf("got %+v, %v", replies, err)
	}
	if !innerOK || !inner.Equal(deadline) {
		t.Fatalf("nested deadline = %v (set %v), want the caller's %v", inner, innerOK, deadline)
	}
}

func TestExpiredDeadlineRunsNoContributor(t *testing.T) {
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "p", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("p", "kernel.voter", 1, c.handler("p", "a")).
		broker()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	replies, err := b.Call(ctx, slots.Kernel, "kernel.voter", nil, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r := replyOf(t, replies, "p"); !errors.Is(r.Err, context.Canceled) {
		t.Errorf("got %+v, want context.Canceled", r)
	}
	if c.did("p") {
		t.Error("handler ran after the deadline")
	}
}

// chain builds kernel.s → p1, p1.s → p2, …, p(n-1).s → pn. Each handler
// calls the next slot; the last one returns "leaf".
func chain(t *testing.T, n int, c *calls) *Broker {
	t.Helper()
	plugins := make([]slots.Plugin, n)
	for i := range plugins {
		plugins[i] = slots.Plugin{ID: fmt.Sprintf("p%d", i+1), Tier: slots.Private, Locality: LocalVerified}
		if i > 0 {
			plugins[i].Requires = []string{plugins[i-1].ID}
		}
	}
	s := newSetup(t, plugins...).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.s", Openness: slots.Extend})
	for _, p := range plugins[:n-1] {
		s.declare(p.ID, slots.SlotSpec{ID: p.ID + ".s", Openness: slots.Extend})
	}
	var b *Broker
	for i, p := range plugins {
		slotID := "kernel.s"
		if i > 0 {
			slotID = plugins[i-1].ID + ".s"
		}
		id := p.ID
		if i == n-1 {
			s.contribute(id, slotID, 1, c.handler(id, "leaf"))
			continue
		}
		s.contribute(id, slotID, 1, func(ctx context.Context, req any) (any, error) {
			c.handler(id, nil)(ctx, req)
			replies, err := b.Call(ctx, id, id+".s", nil, req)
			if err != nil {
				return nil, err
			}
			return replies[0].Value, replies[0].Err
		})
	}
	b = s.broker()
	return b
}

func TestFourNestingLevelsSucceed(t *testing.T) {
	var c calls
	b := chain(t, 4, &c)
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.s", nil, "req")
	if err != nil || replies[0].Err != nil || replies[0].Value != "leaf" {
		t.Fatalf("got %+v, %v; want leaf at depth 4", replies, err)
	}
}

func TestFifthNestingLevelReturnsErrDepth(t *testing.T) {
	var c calls
	b := chain(t, 5, &c)
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.s", nil, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r := replies[0]; !errors.Is(r.Err, ErrDepth) {
		t.Fatalf("got %+v, want ErrDepth", r)
	}
	if c.did("p5") {
		t.Fatal("the fifth level ran")
	}
}

func TestReplyRejectedByValidatorReturnsErrReplyInvalid(t *testing.T) {
	var c calls
	onlyOK := func(reply any) error {
		if reply != "ok" {
			return fmt.Errorf("want ok, got %v", reply)
		}
		return nil
	}
	b := newSetup(t,
		slots.Plugin{ID: "bad", Tier: slots.ThirdParty},
		slots.Plugin{ID: "good", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend, Validator: onlyOK}).
		contribute("bad", "kernel.voter", 1, c.handler("bad", "nope")).
		contribute("good", "kernel.voter", 2, c.handler("good", "ok")).
		broker()
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", nil, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r := replyOf(t, replies, "bad"); !errors.Is(r.Err, ErrReplyInvalid) || r.Value != nil {
		t.Errorf("bad: got %+v, want ErrReplyInvalid and the value dropped", r)
	}
	if r := replyOf(t, replies, "good"); r.Err != nil || r.Value != "ok" {
		t.Errorf("good: got %+v", r)
	}
}

func TestOwnerCannotPassLabelItDoesNotHold(t *testing.T) {
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "images", Tier: slots.Private, Locality: LocalVerified},
		slots.Plugin{ID: "ming", Tier: slots.Private, Grants: []Grant{PromptRead, PromptPrivate}, Locality: LocalVerified, Requires: []string{"images"}},
	).declare("images", slots.SlotSpec{ID: "images.worker", Openness: slots.Extend}).
		declare("images", slots.SlotSpec{ID: "images.prompted", Openness: slots.Extend, Labels: []Label{Prompt}}).
		contribute("ming", "images.worker", 1, c.handler("ming", "a")).
		contribute("ming", "images.prompted", 1, c.handler("ming", "b")).
		broker()

	for _, tc := range []struct {
		slot   string
		labels []Label
	}{
		{"images.worker", []Label{Prompt}},
		{"images.worker", []Label{Private}},
		{"images.prompted", nil}, // the slot's own label counts too
	} {
		replies, err := b.Call(context.Background(), "images", tc.slot, tc.labels, "req")
		if !errors.Is(err, ErrLabelDenied) || replies != nil {
			t.Errorf("%s %v: got %+v, %v; want ErrLabelDenied", tc.slot, tc.labels, replies, err)
		}
	}
	if c.did("ming") {
		t.Fatal("a contributor received a label its owner does not hold")
	}
}

func TestNestedCallKeepsItsCallersLabels(t *testing.T) {
	// images holds prompt.private, so it may receive a private turn. Its
	// worker does not. A nested call that omits the label must still carry it.
	var c calls
	s := newSetup(t,
		slots.Plugin{ID: "images", Tier: slots.Private, Grants: []Grant{PromptRead, PromptPrivate}, Locality: LocalVerified},
		slots.Plugin{ID: "net", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}, Requires: []string{"images"}},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.generate", Openness: slots.Extend}).
		declare("images", slots.SlotSpec{ID: "images.worker", Openness: slots.Extend})
	var b *Broker
	s.contribute("images", "kernel.generate", 1, func(ctx context.Context, req any) (any, error) {
		replies, err := b.Call(ctx, "images", "images.worker", nil, req)
		if err != nil {
			return nil, err
		}
		return replies[0].Value, replies[0].Err
	})
	s.contribute("net", "images.worker", 1, c.handler("net", "leak"))
	b = s.broker()

	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.generate", []Label{Private}, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r := replies[0]; !errors.Is(r.Err, ErrLabelDenied) {
		t.Fatalf("got %+v, want ErrLabelDenied", r)
	}
	if c.did("net") {
		t.Fatal("a nested call delivered private data to a network plugin")
	}
}

func TestCallerMustOwnTheSlot(t *testing.T) {
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "images", Tier: slots.Private},
		slots.Plugin{ID: "other", Tier: slots.Private},
		slots.Plugin{ID: "ming", Tier: slots.Private, Requires: []string{"images"}},
	).declare("images", slots.SlotSpec{ID: "images.worker", Openness: slots.Extend}).
		contribute("ming", "images.worker", 1, c.handler("ming", "a")).
		broker()
	for _, caller := range []string{"other", slots.Kernel, "nobody"} {
		if _, err := b.Call(context.Background(), caller, "images.worker", nil, "req"); !errors.Is(err, ErrCaller) {
			t.Errorf("caller %s: got %v, want ErrCaller", caller, err)
		}
	}
	if c.did("ming") {
		t.Fatal("a non-owner reached a contributor")
	}
}

func TestNestedCallerCannotClaimAnotherIdentity(t *testing.T) {
	// p runs inside a kernel call and claims to be the kernel.
	var c calls
	s := newSetup(t,
		slots.Plugin{ID: "p", Tier: slots.Private},
		slots.Plugin{ID: "q", Tier: slots.Private, Grants: []Grant{PromptRead}},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.a", Openness: slots.Extend}).
		declare(slots.Kernel, slots.SlotSpec{ID: "kernel.b", Openness: slots.Extend})
	var b *Broker
	var nestedErr error
	s.contribute("p", "kernel.a", 1, func(ctx context.Context, req any) (any, error) {
		_, nestedErr = b.Call(ctx, slots.Kernel, "kernel.b", []Label{Prompt}, req)
		return nil, nil
	})
	s.contribute("q", "kernel.b", 1, c.handler("q", "a"))
	b = s.broker()
	if _, err := b.Call(context.Background(), slots.Kernel, "kernel.a", nil, "req"); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !errors.Is(nestedErr, ErrCaller) {
		t.Fatalf("nested call as kernel: got %v, want ErrCaller", nestedErr)
	}
	if c.did("q") {
		t.Fatal("an impersonated call reached a contributor")
	}
}

func TestUnknownSlotAndWrongContributionType(t *testing.T) {
	s := newSetup(t)
	if err := slots.Declare[string](s.r, slots.Kernel, slots.SlotSpec{ID: "kernel.str", Openness: slots.Sealed, MinTier: slots.Internal}); err != nil {
		t.Fatal(err)
	}
	if err := s.r.Contribute(slots.Kernel, "kernel.str", 1, "not a handler"); err != nil {
		t.Fatal(err)
	}
	b := s.broker()
	if _, err := b.Call(context.Background(), slots.Kernel, "kernel.missing", nil, nil); !errors.Is(err, slots.ErrUnknown) {
		t.Errorf("unknown slot: got %v, want slots.ErrUnknown", err)
	}
	if _, err := b.Call(context.Background(), slots.Kernel, "kernel.str", nil, nil); !errors.Is(err, ErrNotHandler) {
		t.Errorf("string slot: got %v, want ErrNotHandler", err)
	}
}

func TestHandlerErrorAndSpans(t *testing.T) {
	boom := errors.New("boom")
	var mu sync.Mutex
	var spans []Span
	s := newSetup(t,
		slots.Plugin{ID: "ok", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
		slots.Plugin{ID: "fails", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
		slots.Plugin{ID: "blind", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend, Labels: []Label{Prompt}}).
		contribute("ok", "kernel.voter", 1, func(context.Context, any) (any, error) { return "v", nil }).
		contribute("fails", "kernel.voter", 2, func(context.Context, any) (any, error) { return "x", boom }).
		contribute("blind", "kernel.voter", 3, func(context.Context, any) (any, error) { return "v", nil })
	if _, err := s.r.Resolve(nil); err != nil {
		t.Fatal(err)
	}
	b := New(s.r, func(sp Span) {
		mu.Lock()
		spans = append(spans, sp)
		mu.Unlock()
	})
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", nil, "req")
	if err != nil {
		t.Fatal(err)
	}
	if r := replyOf(t, replies, "fails"); !errors.Is(r.Err, boom) || r.Value != nil {
		t.Errorf("fails: got %+v, want boom and no value", r)
	}
	b.flushSpans() // spans reach onSpan from the span goroutine
	want := map[string]Outcome{"ok": OutcomeOK, "fails": OutcomeError, "blind": OutcomeLabelDenied}
	mu.Lock()
	defer mu.Unlock()
	if len(spans) != len(want) {
		t.Fatalf("got %d spans, want %d: %+v", len(spans), len(want), spans)
	}
	for _, sp := range spans {
		if sp.Caller != slots.Kernel || sp.Slot != "kernel.voter" || sp.Depth != 1 || sp.Outcome != want[sp.Plugin] || sp.Latency < 0 {
			t.Errorf("span %+v", sp)
		}
	}

	// A refused call records one span with no plugin.
	spans = spans[:0]
	mu.Unlock()
	_, err = b.Call(context.Background(), "nobody", "kernel.voter", nil, "req")
	b.flushSpans()
	mu.Lock()
	if !errors.Is(err, ErrCaller) || len(spans) != 1 || spans[0].Plugin != "" || spans[0].Outcome != OutcomeRefused {
		t.Fatalf("refused call: err %v, spans %+v", err, spans)
	}
}

// threeContributors builds kernel.voter with contributors a, b and c, and
// a disabled plugin d that also contributed.
func threeContributors(t *testing.T, c *calls) *Broker {
	t.Helper()
	s := newSetup(t,
		slots.Plugin{ID: "a", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
		slots.Plugin{ID: "b", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
		slots.Plugin{ID: "c", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
		slots.Plugin{ID: "d", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("a", "kernel.voter", 1, c.handler("a", "va")).
		contribute("b", "kernel.voter", 2, c.handler("b", "vb")).
		contribute("c", "kernel.voter", 3, c.handler("c", "vc")).
		contribute("d", "kernel.voter", 4, c.handler("d", "vd"))
	if _, err := s.r.Resolve([]string{"d"}); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return New(s.r, nil)
}

func TestCallPluginReachesOnlyNamed(t *testing.T) {
	var c calls
	b := threeContributors(t, &c)
	r, err := b.CallPlugin(context.Background(), slots.Kernel, "kernel.voter", "b", []Label{Prompt}, "req")
	if err != nil || r.Plugin != "b" || r.Err != nil || r.Value != "vb" {
		t.Fatalf("got %+v, %v; want value vb from b", r, err)
	}
	for _, p := range []string{"a", "c", "d"} {
		if c.did(p) {
			t.Errorf("%s ran; only b was named", p)
		}
	}

	for _, p := range []string{"nobody", "d"} {
		var c calls
		b := threeContributors(t, &c)
		r, err := b.CallPlugin(context.Background(), slots.Kernel, "kernel.voter", p, nil, "req")
		if !errors.Is(err, ErrNoContributor) || r != (Reply{}) {
			t.Errorf("%s: got %+v, %v; want ErrNoContributor", p, r, err)
		}
		if len(c.ran) != 0 {
			t.Errorf("%s: %v ran", p, c.ran)
		}
	}
}

func TestCallPluginAppliesCallChecks(t *testing.T) {
	var c calls
	s := newSetup(t,
		slots.Plugin{ID: "net", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}, Locality: LocalVerified},
		slots.Plugin{ID: "images", Tier: slots.Private},
		slots.Plugin{ID: "bad", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend, Validator: func(v any) error {
		if v != "ok" {
			return errors.New("not ok")
		}
		return nil
	}}).
		contribute("net", "kernel.voter", 1, c.handler("net", "ok")).
		contribute("bad", "kernel.voter", 2, c.handler("bad", "nope"))
	b := s.broker()

	// Label: a private call to a contributor without prompt.private.
	r, err := b.CallPlugin(context.Background(), slots.Kernel, "kernel.voter", "net", []Label{Private}, "req")
	if err != nil || !errors.Is(r.Err, ErrLabelDenied) || r.Value != nil {
		t.Errorf("private: got %+v, %v; want ErrLabelDenied in the reply", r, err)
	}
	if c.did("net") {
		t.Error("net saw a private request")
	}

	// Caller: not the slot's owner.
	if _, err := b.CallPlugin(context.Background(), "images", "kernel.voter", "net", nil, "req"); !errors.Is(err, ErrCaller) {
		t.Errorf("non-owner: got %v, want ErrCaller", err)
	}

	// Validator.
	if r, err := b.CallPlugin(context.Background(), slots.Kernel, "kernel.voter", "bad", nil, "req"); err != nil || !errors.Is(r.Err, ErrReplyInvalid) {
		t.Errorf("validator: got %+v, %v; want ErrReplyInvalid", r, err)
	}

	// Depth: a call made from inside a handler already at MaxDepth.
	ctx := context.WithValue(context.Background(), frameKey{}, &frame{plugin: slots.Kernel, depth: MaxDepth})
	if _, err := b.CallPlugin(ctx, slots.Kernel, "kernel.voter", "net", nil, "req"); !errors.Is(err, ErrDepth) {
		t.Errorf("depth: got %v, want ErrDepth", err)
	}
	if c.did("net") {
		t.Error("net ran on a refused call")
	}
}

// spanLog collects spans from a broker.
type spanLog struct {
	mu    sync.Mutex
	spans []Span
}

func (l *spanLog) add(s Span) {
	l.mu.Lock()
	l.spans = append(l.spans, s)
	l.mu.Unlock()
}

func (l *spanLog) outcome(plugin string) Outcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.spans {
		if s.Plugin == plugin {
			return s.Outcome
		}
	}
	return ""
}

func TestHandlerPanicIsContained(t *testing.T) {
	var c calls
	var log spanLog
	s := newSetup(t,
		slots.Plugin{ID: "panics", Tier: slots.ThirdParty},
		slots.Plugin{ID: "after", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("panics", "kernel.voter", 1, func(context.Context, any) (any, error) { panic("kaboom") }).
		contribute("after", "kernel.voter", 2, c.handler("after", "v"))
	if _, err := s.r.Resolve(nil); err != nil {
		t.Fatal(err)
	}
	b := New(s.r, log.add)
	defer b.Close()

	// Both delivery paths: a context with no deadline calls directly.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, ctx := range []context.Context{context.Background(), ctx} {
		replies, err := b.Call(ctx, slots.Kernel, "kernel.voter", nil, "req")
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if r := replyOf(t, replies, "panics"); !errors.Is(r.Err, ErrPanic) || r.Value != nil {
			t.Errorf("panics: got %+v, want ErrPanic", r)
		}
		if r := replyOf(t, replies, "after"); r.Err != nil || r.Value != "v" {
			t.Errorf("after: got %+v, want v", r)
		}
	}
	b.flushSpans()
	if o := log.outcome("panics"); o != OutcomePanic {
		t.Errorf("span outcome %q, want %q", o, OutcomePanic)
	}
}

func TestHandlerIgnoringDeadline(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	var log spanLog
	s := newSetup(t,
		slots.Plugin{ID: "slow", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("slow", "kernel.voter", 1, func(context.Context, any) (any, error) {
			defer close(finished)
			<-release // ignores ctx
			return "late", nil
		})
	if _, err := s.r.Resolve(nil); err != nil {
		t.Fatal(err)
	}
	b := New(s.r, log.add)
	defer b.Close()

	const deadline = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	start := time.Now()
	replies, err := b.Call(ctx, slots.Kernel, "kernel.voter", nil, "req")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if elapsed > deadline+50*time.Millisecond {
		t.Errorf("Call took %v, want under %v", elapsed, deadline+50*time.Millisecond)
	}
	if r := replies[0]; !errors.Is(r.Err, context.DeadlineExceeded) || r.Value != nil {
		t.Errorf("got %+v, want DeadlineExceeded and no value", r)
	}
	// The handler's late reply is dropped: it returns into nothing.
	close(release)
	<-finished
	if replies[0].Value != nil {
		t.Errorf("late reply reached the caller: %+v", replies[0])
	}
	b.flushSpans()
	if o := log.outcome("slow"); o != OutcomeDeadline {
		t.Errorf("span outcome %q, want %q", o, OutcomeDeadline)
	}
}

func TestBlockingSpanConsumer(t *testing.T) {
	block := make(chan struct{})
	s := newSetup(t,
		slots.Plugin{ID: "p", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("p", "kernel.voter", 1, func(context.Context, any) (any, error) { return "v", nil })
	if _, err := s.r.Resolve(nil); err != nil {
		t.Fatal(err)
	}
	b := New(s.r, func(Span) { <-block })
	defer b.Close()
	defer close(block)

	const n = spanQueueSize + 100
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range n {
			if _, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", nil, "req"); err != nil {
				t.Errorf("Call: %v", err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Call blocked on the span consumer")
	}
	// One span is stuck in onSpan, spanQueueSize wait in the queue.
	if got, want := b.DroppedSpans(), uint64(n-spanQueueSize-1); got < want {
		t.Errorf("DroppedSpans() = %d, want at least %d", got, want)
	}
}

func TestWorkspacePathNeedsWorkspaceRead(t *testing.T) {
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "reader", Tier: slots.ThirdParty, Grants: []Grant{WorkspaceRead}},
		slots.Plugin{ID: "blind", Tier: slots.ThirdParty, Grants: []Grant{PromptRead}},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		contribute("reader", "kernel.voter", 1, c.handler("reader", "r")).
		contribute("blind", "kernel.voter", 2, c.handler("blind", "b")).
		broker()
	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", []Label{WorkspacePath}, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r := replyOf(t, replies, "reader"); r.Err != nil || r.Value != "r" {
		t.Errorf("reader: got %+v, want r", r)
	}
	if r := replyOf(t, replies, "blind"); !errors.Is(r.Err, ErrLabelDenied) {
		t.Errorf("blind: got %+v, want ErrLabelDenied", r)
	}
	if c.did("blind") {
		t.Error("blind received a workspace path")
	}
}

// TestBrokerPrivateGateHardCoded swaps in a table that wrongly lets every
// plugin hold every label. The broker still refuses private data to the
// third-party tier, and to any plugin that is not local-verified: those
// checks are written in the broker, not read from labels.json.
func TestBrokerPrivateGateHardCoded(t *testing.T) {
	wrongTable = func(wire.Tier, wire.Locality, wire.Label) bool { return true }
	t.Cleanup(func() { wrongTable = nil })

	all := []Grant{PromptRead, PromptPrivate, WorkspaceRead}
	var c calls
	b := newSetup(t,
		slots.Plugin{ID: "third", Tier: slots.ThirdParty, Grants: all, Locality: LocalVerified},
		slots.Plugin{ID: "network", Tier: slots.Private, Grants: all, Locality: Network},
		slots.Plugin{ID: "trusted", Tier: slots.Private, Grants: all, Locality: LocalVerified, Requires: []string{"third"}},
		slots.Plugin{ID: "blind", Tier: slots.ThirdParty},
	).declare(slots.Kernel, slots.SlotSpec{ID: "kernel.voter", Openness: slots.Extend}).
		declare(slots.Kernel, slots.SlotSpec{ID: "kernel.prompt", Openness: slots.Extend}).
		declare("third", slots.SlotSpec{ID: "third.open", Openness: slots.Extend}).
		contribute("third", "kernel.voter", 1, c.handler("third", "a")).
		contribute("network", "kernel.voter", 2, c.handler("network", "b")).
		contribute("trusted", "kernel.voter", 3, c.handler("trusted", "c")).
		contribute("blind", "kernel.prompt", 1, c.handler("blind", "d")).
		contribute("trusted", "third.open", 1, c.handler("trusted", "e")).
		broker()

	replies, err := b.Call(context.Background(), slots.Kernel, "kernel.voter", []Label{Private}, "req")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	for _, p := range []string{"third", "network"} {
		if r := replyOf(t, replies, p); !errors.Is(r.Err, ErrLabelDenied) || r.Value != nil {
			t.Errorf("%s: got %+v, want ErrLabelDenied and no value", p, r)
		}
		if r, err := b.CallPlugin(context.Background(), slots.Kernel, "kernel.voter", p, []Label{Private}, "req"); err != nil || !errors.Is(r.Err, ErrLabelDenied) {
			t.Errorf("CallPlugin %s: got %+v, %v; want ErrLabelDenied", p, r, err)
		}
		if c.did(p) {
			t.Errorf("%s: handler ran; private data passed the hard-coded gate", p)
		}
	}
	if r := replyOf(t, replies, "trusted"); r.Err != nil || r.Value != "c" {
		t.Errorf("trusted: got %+v, want value c", r)
	}
	// The third-party tier cannot pass private data as a caller either.
	if replies, err := b.Call(context.Background(), "third", "third.open", []Label{Private}, "req"); !errors.Is(err, ErrLabelDenied) || replies != nil {
		t.Errorf("Call from third: got %+v, %v; want ErrLabelDenied", replies, err)
	}

	// The grant check itself comes from the table: with the wrong table, a
	// plugin with no grants receives the prompt.
	replies, err = b.Call(context.Background(), slots.Kernel, "kernel.prompt", []Label{Prompt}, "req")
	if err != nil {
		t.Fatalf("Call kernel.prompt: %v", err)
	}
	if r := replyOf(t, replies, "blind"); r.Err != nil || r.Value != "d" {
		t.Errorf("blind: got %+v, want value d from the swapped table", r)
	}
}
