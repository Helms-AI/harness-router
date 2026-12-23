package serve

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/data/datav1"
	"github.com/ryanhelms/harness-router/sdk/go/rpc"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// defaultDeadline is the deadline of a broker call whose ctx has none.
const defaultDeadline = 30 * time.Second

// maxDeadline is the longest deadline_ms the protocol allows.
const maxDeadline = 600000 * time.Millisecond

// host is the sdk.Host of a process plugin. It speaks the protocol:
//   - State uses host.state.get, host.state.put and host.state.delete.
//   - Record uses host.record.
//   - Broker uses slot.call, only for slots the plugin declared.
//   - Workspace fails: schema 0.1 has no host.workspace.
//   - Dir is empty: a process plugin keeps its data through State.
//   - Config has no settings: schema 0.1 has no method to read them.
type host struct {
	peer *rpc.Peer
	// owned is the set of slots the plugin declared. Register fills it
	// before the first request; it is read-only after.
	owned map[string]bool
}

var _ sdk.Host = (*host)(nil)

func (h *host) Config() sdk.Config { return noSettings{} }

// noSettings is the Config of a plugin without settings.
type noSettings struct{}

// Decode leaves v unchanged.
func (noSettings) Decode(any) error { return nil }

func (h *host) Broker() sdk.Broker { return broker{h: h} }

// Record sends event to host.record. The kernel stamps and sanitizes it.
func (h *host) Record(ctx context.Context, event datav1.Event) error {
	if err := event.Validate(); err != nil {
		return fail(wire.ErrorCodeInvalidRequest, "event failed the schema")
	}
	return h.peer.Call(ctx, "host.record", map[string]any{"event": event}, &wire.Empty{})
}

// Workspace always fails with unavailable: schema 0.1 has no
// host.workspace method.
func (h *host) Workspace(string) (sdk.Workspace, error) {
	return sdk.Workspace{}, fail(wire.ErrorCodeUnavailable, "host.workspace is unavailable in schema 0.1")
}

func (h *host) State() sdk.State { return state{h: h} }

// Dir is empty: a process plugin has no data directory of its own.
func (h *host) Dir() string { return "" }

// state is the plugin's key-value store on the host. Values travel as
// standard base64.
type state struct{ h *host }

type stateParams struct {
	Key   wire.StateKey    `json:"key"`
	Value *wire.StateValue `json:"value,omitempty"`
}

func (s state) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := sdk.CheckStateKey(key); err != nil {
		return nil, false, err
	}
	var res wire.StateGetResult
	if err := s.h.peer.Call(ctx, "host.state.get", stateParams{Key: wire.StateKey(key)}, &res); err != nil {
		return nil, false, err
	}
	if res.Validate() != nil || res.Found != (res.Value != nil) {
		return nil, false, fail(wire.ErrorCodeInvalidReply, "host.state.get reply is inconsistent")
	}
	if !res.Found {
		return nil, false, nil
	}
	b, err := base64.StdEncoding.DecodeString(string(*res.Value))
	if err != nil || len(b) > sdk.MaxStateValueLen {
		return nil, false, fail(wire.ErrorCodeInvalidReply, "host.state.get value is not valid base64 within the limit")
	}
	return b, true, nil
}

func (s state) Put(ctx context.Context, key string, value []byte) error {
	if err := sdk.CheckStateKey(key); err != nil {
		return err
	}
	if err := sdk.CheckStateValue(value); err != nil {
		return err
	}
	v := wire.StateValue(base64.StdEncoding.EncodeToString(value))
	return s.h.peer.Call(ctx, "host.state.put", stateParams{Key: wire.StateKey(key), Value: &v}, &wire.Empty{})
}

func (s state) Delete(ctx context.Context, key string) error {
	if err := sdk.CheckStateKey(key); err != nil {
		return err
	}
	return s.h.peer.Call(ctx, "host.state.delete", stateParams{Key: wire.StateKey(key)}, &wire.Empty{})
}

// broker calls the plugin's own slots through slot.call. Each Reply's
// Value is the contributor's reply as raw JSON (a json.RawMessage), not a
// generated Go type: the plugin decodes it with the contract's types.
type broker struct{ h *host }

type brokerParams struct {
	Slot       wire.SlotID     `json:"slot"`
	Method     wire.MethodName `json:"method"`
	Labels     wire.Labels     `json:"labels"`
	DeadlineMS wire.DeadlineMS `json:"deadline_ms"`
	Plugin     *wire.PluginID  `json:"plugin,omitempty"`
	Params     json.RawMessage `json:"params"`
}

func (b broker) Call(ctx context.Context, slot string, labels []sdk.Label, env sdk.Envelope) ([]sdk.Reply, error) {
	out, err := b.call(ctx, slot, nil, labels, env)
	if err != nil {
		return nil, err
	}
	replies := make([]sdk.Reply, len(out.Replies))
	for i, r := range out.Replies {
		replies[i] = toReply(r)
	}
	return replies, nil
}

func (b broker) CallPlugin(ctx context.Context, slot, plugin string, labels []sdk.Label, env sdk.Envelope) (sdk.Reply, error) {
	id := wire.PluginID(plugin)
	if id.Validate() != nil {
		return sdk.Reply{}, fail(wire.ErrorCodeInvalidRequest, "invalid plugin ID")
	}
	out, err := b.call(ctx, slot, &id, labels, env)
	if err != nil {
		return sdk.Reply{}, err
	}
	if len(out.Replies) != 1 || out.Replies[0].Plugin != id {
		return sdk.Reply{}, fail(wire.ErrorCodeInvalidReply, "slot.call did not return the named plugin's reply")
	}
	return toReply(out.Replies[0]), nil
}

func (b broker) call(ctx context.Context, slot string, plugin *wire.PluginID, labels []sdk.Label, env sdk.Envelope) (wire.SlotReplies, error) {
	var out wire.SlotReplies
	if !b.h.owned[slot] {
		return out, fail(wire.ErrorCodeCaller, "the plugin may call only slots it declared")
	}
	p := brokerParams{
		Slot:   wire.SlotID(slot),
		Method: wire.MethodName(env.Method),
		Labels: append(wire.Labels{}, labels...),
		Plugin: plugin,
	}
	if p.Method.Validate() != nil || p.Labels.Validate() != nil {
		return out, fail(wire.ErrorCodeInvalidRequest, "invalid method or labels")
	}
	switch {
	case len(env.Params) > 0 && env.Value != nil:
		return out, fail(wire.ErrorCodeInvalidRequest, "set exactly one of params and value")
	case len(env.Params) > 0:
		p.Params = env.Params
	case env.Value != nil:
		raw, err := json.Marshal(env.Value)
		if err != nil {
			return out, fail(wire.ErrorCodeInvalidRequest, "value does not encode")
		}
		p.Params = raw
	default:
		return out, fail(wire.ErrorCodeInvalidRequest, "no params")
	}
	d := defaultDeadline
	if dl, ok := ctx.Deadline(); ok {
		d = time.Until(dl)
	}
	if d < time.Millisecond {
		return out, fail(wire.ErrorCodeDeadline, "deadline passed")
	}
	p.DeadlineMS = wire.DeadlineMS(min(d, maxDeadline) / time.Millisecond)

	if err := b.h.peer.Call(ctx, "slot.call", p, &out); err != nil {
		return out, err
	}
	if out.Validate() != nil {
		return out, fail(wire.ErrorCodeInvalidReply, "slot.call reply failed the schema")
	}
	return out, nil
}

func toReply(r wire.SlotReply) sdk.Reply {
	rep := sdk.Reply{Plugin: string(r.Plugin)}
	if r.Error != nil {
		e := &rpc.Error{Code: r.Error.Code}
		if r.Error.Message != nil {
			e.Message = *r.Error.Message
		}
		rep.Err = e
		return rep
	}
	rep.Value = r.Value
	return rep
}
