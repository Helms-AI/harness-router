package serve_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/contract/voterv1"
	"github.com/ryanhelms/harness-router/sdk/go/rpc"
	"github.com/ryanhelms/harness-router/sdk/go/serve"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// countingVoter is a voter.v1 implementation that counts its calls.
type countingVoter struct{ calls atomic.Int64 }

func (v *countingVoter) Describe(context.Context, voterv1.DescribeRequest) (voterv1.DescribeReply, error) {
	v.calls.Add(1)
	return voterv1.DescribeReply{Name: "Counting voter", Questions: []voterv1.Question{voterv1.QuestionConfirmRule}}, nil
}

func (v *countingVoter) ConfirmRule(context.Context, voterv1.ConfirmRuleRequest) (voterv1.ConfirmRuleReply, error) {
	v.calls.Add(1)
	return voterv1.ConfirmRuleReply{Decision: voterv1.DecisionLocal, Confidence: 0.75}, nil
}

func (v *countingVoter) ScoreWorkTypes(context.Context, voterv1.ScoreWorkTypesRequest) (voterv1.ScoreWorkTypesReply, error) {
	v.calls.Add(1)
	return voterv1.ScoreWorkTypesReply{Matches: []voterv1.Match{}}, nil
}

// testPlugin contributes its voter and keeps the host Register gave it.
type testPlugin struct {
	voter *countingVoter
	mu    sync.Mutex
	host  sdk.Host
}

func (p *testPlugin) Manifest() sdk.Manifest {
	return sdk.Manifest{ID: "test-voter", Version: "0.1.0", Schema: wire.SchemaVersionValue, Grants: []wire.Grant{"prompt.read"}}
}

func (p *testPlugin) Register(r sdk.Registrar) error {
	p.mu.Lock()
	p.host = r.Host()
	p.mu.Unlock()
	return voterv1.Slot.Contribute(r, p.voter)
}

func (p *testPlugin) Host() sdk.Host {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.host
}

// fakeHost is the router's side of the connection: a peer that serves
// host.state.* from a map.
type fakeHost struct {
	peer  *rpc.Peer
	mu    sync.Mutex
	state map[string]string
}

// start serves p over in-memory pipes and returns the host's peer. Cleanup
// closes the connection and waits for Serve to return.
func start(t *testing.T, p sdk.Plugin) *fakeHost {
	t.Helper()
	toPlugin, hostOut := io.Pipe()
	hostIn, fromPlugin := io.Pipe()
	h := &fakeHost{peer: rpc.NewPeer(hostIn, hostOut), state: map[string]string{}}
	h.handleState()

	done := make(chan error, 1)
	go func() { done <- serve.Serve(context.Background(), p, toPlugin, fromPlugin) }()
	t.Cleanup(func() {
		_ = h.peer.Close()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return h
}

func (h *fakeHost) handleState() {
	type keyParams struct {
		Key   wire.StateKey    `json:"key"`
		Value *wire.StateValue `json:"value"`
	}
	decode := func(raw json.RawMessage) (keyParams, error) {
		var k keyParams
		if err := json.Unmarshal(raw, &k); err != nil || k.Key.Validate() != nil {
			return k, &rpc.Error{Code: wire.ErrorCodeInvalidRequest}
		}
		return k, nil
	}
	h.peer.Handle("host.state.get", func(_ context.Context, raw json.RawMessage) (any, error) {
		k, err := decode(raw)
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		v, ok := h.state[string(k.Key)]
		if !ok {
			return wire.StateGetResult{Found: false}, nil
		}
		sv := wire.StateValue(v)
		return wire.StateGetResult{Found: true, Value: &sv}, nil
	})
	h.peer.Handle("host.state.put", func(_ context.Context, raw json.RawMessage) (any, error) {
		k, err := decode(raw)
		if err != nil || k.Value == nil {
			return nil, &rpc.Error{Code: wire.ErrorCodeInvalidRequest}
		}
		h.mu.Lock()
		h.state[string(k.Key)] = string(*k.Value)
		h.mu.Unlock()
		return wire.Empty{}, nil
	})
	h.peer.Handle("host.state.delete", func(_ context.Context, raw json.RawMessage) (any, error) {
		k, err := decode(raw)
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		delete(h.state, string(k.Key))
		h.mu.Unlock()
		return wire.Empty{}, nil
	})
}

func code(t *testing.T, err error) wire.ErrorCode {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v is not an *rpc.Error", err)
	}
	return e.Code
}

func initialize(t *testing.T, h *fakeHost) {
	t.Helper()
	var m wire.Manifest
	if err := h.peer.Call(context.Background(), "initialize", map[string]any{"schema": "0.1"}, &m); err != nil {
		t.Fatalf("initialize: %v", err)
	}
}

func TestServeInitializeRegister(t *testing.T) {
	ctx := context.Background()
	p := &testPlugin{voter: &countingVoter{}}
	h := start(t, p)

	err := h.peer.Call(ctx, "register", nil, nil)
	if c := code(t, err); c != wire.ErrorCodeInvalidRequest {
		t.Errorf("register before initialize: code %s, want invalid_request", c)
	}

	for _, params := range []any{
		map[string]any{"schema": "0.2"},
		map[string]any{},
		map[string]any{"schema": "0.1", "extra": true},
		nil,
	} {
		err := h.peer.Call(ctx, "initialize", params, nil)
		if c := code(t, err); c != wire.ErrorCodeInvalidRequest {
			t.Errorf("initialize %v: code %s, want invalid_request", params, c)
		}
	}

	var m wire.Manifest
	if err := h.peer.Call(ctx, "initialize", map[string]any{"schema": "0.1"}, &m); err != nil {
		t.Fatalf("initialize 0.1: %v", err)
	}
	if m.ID != "test-voter" || m.Version != "0.1.0" || m.Schema != wire.SchemaVersionValue {
		t.Errorf("manifest = %+v", m)
	}

	var reg wire.Registration
	if err := h.peer.Call(ctx, "register", nil, &reg); err != nil {
		t.Fatalf("register: %v", err)
	}
	if len(reg.Slots) != 0 || len(reg.Contributions) != 1 ||
		reg.Contributions[0].Slot != "kernel.decision.voter" || reg.Contributions[0].Contract != "voter.v1" {
		t.Errorf("registration = %+v, want one voter.v1 contribution to kernel.decision.voter", reg)
	}
	if n := p.voter.calls.Load(); n != 0 {
		t.Errorf("voter ran %d times during initialize and register", n)
	}
}

func slotCall(h *fakeHost, slot, method string, params json.RawMessage) (wire.SlotReplies, error) {
	var out wire.SlotReplies
	err := h.peer.Call(context.Background(), "slot.call", map[string]any{
		"slot":        slot,
		"method":      method,
		"labels":      []string{"prompt"},
		"deadline_ms": 5000,
		"params":      params,
	}, &out)
	return out, err
}

func TestServeSlotCall(t *testing.T) {
	p := &testPlugin{voter: &countingVoter{}}
	h := start(t, p)
	initialize(t, h)

	valid := json.RawMessage(`{"rule":{"name":"docs","harness":"","workspace_matched":false,"keywords":["readme"],"target":"local"},"latest_human":"fix the readme"}`)
	out, err := slotCall(h, "kernel.decision.voter", "confirm_rule", valid)
	if err != nil {
		t.Fatalf("confirm_rule: %v", err)
	}
	if len(out.Replies) != 1 || out.Replies[0].Plugin != "test-voter" || out.Replies[0].Error != nil {
		t.Fatalf("replies = %+v", out)
	}
	var rep voterv1.ConfirmRuleReply
	if err := json.Unmarshal(out.Replies[0].Value, &rep); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if rep.Decision != voterv1.DecisionLocal || rep.Confidence != 0.75 {
		t.Errorf("reply = %+v", rep)
	}
	if n := p.voter.calls.Load(); n != 1 {
		t.Fatalf("voter ran %d times, want 1", n)
	}

	// The rule carries a workspace path: invalid for voter.v1.
	invalid := json.RawMessage(`{"rule":{"name":"docs","harness":"","workspace_matched":false,"keywords":["readme"],"target":"local","workspace":"/home/u"},"latest_human":"fix the readme"}`)
	_, err = slotCall(h, "kernel.decision.voter", "confirm_rule", invalid)
	if c := code(t, err); c != wire.ErrorCodeInvalidRequest {
		t.Errorf("invalid request: code %s, want invalid_request", c)
	}
	_, err = slotCall(h, "kernel.decision.voter", "no_such_method", valid)
	if c := code(t, err); c != wire.ErrorCodeUnknownMethod {
		t.Errorf("unknown method: code %s, want unknown_method", c)
	}
	_, err = slotCall(h, "other.slot", "confirm_rule", valid)
	if c := code(t, err); c != wire.ErrorCodeUnknownSlot {
		t.Errorf("unknown slot: code %s, want unknown_slot", c)
	}
	err = h.peer.Call(context.Background(), "slot.call", map[string]any{
		"slot": "kernel.decision.voter", "method": "confirm_rule", "labels": []string{"prompt"}, "params": valid,
	}, nil)
	if c := code(t, err); c != wire.ErrorCodeInvalidRequest {
		t.Errorf("missing deadline_ms: code %s, want invalid_request", c)
	}
	if n := p.voter.calls.Load(); n != 1 {
		t.Errorf("voter ran %d times, want 1: a refused call reached it", n)
	}

	// An error never carries the host's text back.
	secret := "zz-secret-prompt-zz"
	bad := json.RawMessage(`{"rule":{"name":"docs","harness":"","workspace_matched":false,"keywords":["readme"],"target":"local"},"latest_human":"` + secret + `","extra":"` + secret + `"}`)
	_, err = slotCall(h, "kernel.decision.voter", "confirm_rule", bad)
	if err == nil {
		t.Fatal("request with an unknown field was accepted")
	}
	if b, _ := json.Marshal(err); strings.Contains(err.Error(), secret) || strings.Contains(string(b), secret) {
		t.Errorf("error repeats the request text: %v", err)
	}
}

func TestServeHostState(t *testing.T) {
	ctx := context.Background()
	p := &testPlugin{voter: &countingVoter{}}
	h := start(t, p)
	initialize(t, h)
	st := p.Host().State()

	if _, found, err := st.Get(ctx, "count"); err != nil || found {
		t.Fatalf("Get before Put: found %v, err %v", found, err)
	}
	value := []byte{0, 1, 2, 'x', 0xff}
	if err := st.Put(ctx, "count", value); err != nil {
		t.Fatalf("Put: %v", err)
	}
	h.mu.Lock()
	stored := h.state["count"]
	h.mu.Unlock()
	if stored != base64.StdEncoding.EncodeToString(value) {
		t.Errorf("host stored %q, want standard base64", stored)
	}
	got, found, err := st.Get(ctx, "count")
	if err != nil || !found || string(got) != string(value) {
		t.Fatalf("Get = %v, %v, %v; want %v", got, found, err, value)
	}
	if err := st.Delete(ctx, "count"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, found, err := st.Get(ctx, "count"); err != nil || found {
		t.Fatalf("Get after Delete: found %v, err %v", found, err)
	}

	if err := st.Put(ctx, "Bad/Key", nil); !errors.Is(err, sdk.ErrStateKey) {
		t.Errorf("Put with a bad key: %v, want ErrStateKey", err)
	}
	if err := st.Put(ctx, "big", make([]byte, sdk.MaxStateValueLen+1)); !errors.Is(err, sdk.ErrStateValue) {
		t.Errorf("Put with a large value: %v, want ErrStateValue", err)
	}
	if p.Host().Dir() != "" {
		t.Errorf("Dir() = %q, want empty", p.Host().Dir())
	}
}

func TestServeWorkspaceUnavailable(t *testing.T) {
	p := &testPlugin{voter: &countingVoter{}}
	// initialize returns after Register ran, so Host is set.
	initialize(t, start(t, p))
	_, err := p.Host().Workspace("/tmp")
	var e *rpc.Error
	if !errors.As(err, &e) || e.Code != wire.ErrorCodeUnavailable {
		t.Fatalf("Workspace: %v, want an unavailable *rpc.Error", err)
	}
}

// dupPlugin contributes twice to one slot.
type dupPlugin struct{}

func (dupPlugin) Manifest() sdk.Manifest {
	return sdk.Manifest{ID: "dup", Version: "0.1.0", Schema: wire.SchemaVersionValue}
}

func (dupPlugin) Register(r sdk.Registrar) error {
	if err := voterv1.Slot.Contribute(r, &countingVoter{}); err != nil {
		return err
	}
	return voterv1.Slot.Contribute(r, &countingVoter{})
}

func TestServeRegisterFailure(t *testing.T) {
	h := start(t, dupPlugin{})
	initialize(t, h)
	err := h.peer.Call(context.Background(), "register", nil, nil)
	if c := code(t, err); c != wire.ErrorCodeInternal {
		t.Errorf("register: code %s, want internal", c)
	}
}

func TestServeContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	toPlugin, hostOut := io.Pipe()
	hostIn, fromPlugin := io.Pipe()
	host := rpc.NewPeer(hostIn, hostOut)
	defer host.Close()
	done := make(chan error, 1)
	go func() {
		done <- serve.Serve(ctx, &testPlugin{voter: &countingVoter{}}, toPlugin, fromPlugin)
	}()
	var m wire.Manifest
	if err := host.Call(context.Background(), "initialize", map[string]any{"schema": "0.1"}, &m); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Serve after cancel = %v, want context.Canceled", err)
	}
}

func TestServeBrokerOwnedSlotsOnly(t *testing.T) {
	p := &testPlugin{voter: &countingVoter{}}
	h := start(t, p)
	initialize(t, h)
	var called atomic.Bool
	h.peer.Handle("slot.call", func(context.Context, json.RawMessage) (any, error) {
		called.Store(true)
		return nil, &rpc.Error{Code: wire.ErrorCodeCaller}
	})
	_, err := p.Host().Broker().Call(context.Background(), "kernel.decision.voter", []sdk.Label{sdk.Prompt},
		sdk.Envelope{Method: "describe", Params: json.RawMessage(`{}`)})
	if c := code(t, err); c != wire.ErrorCodeCaller {
		t.Errorf("Broker().Call on a slot the plugin does not own: code %s, want caller", c)
	}
	if called.Load() {
		t.Error("the refused call reached the host")
	}
}
