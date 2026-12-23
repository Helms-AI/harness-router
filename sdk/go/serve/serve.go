// Package serve runs a Go plugin as a process: it speaks the plugin protocol
// (sdk/schema/v0.1/openrpc.json) over stdin and stdout.
//
//	func main() {
//		if err := serve.Run(myPlugin{}); err != nil {
//			os.Exit(1)
//		}
//	}
//
// The host calls three methods:
//   - initialize checks the schema version and returns the manifest.
//   - register returns the plugin's Registration. Serve runs Register once,
//     before it reads the first request; Register must start nothing.
//   - slot.call delivers params to the plugin's contribution to a slot,
//     through the contract's adapter, which validates the request and the
//     reply. The result is one SlotReply that carries the reply value. A
//     failure is a JSON-RPC error with a fixed message.
//
// Serve never logs, and no error it returns or sends repeats request text.
package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/rpc"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// Run serves p over stdin and stdout until the host closes stdin. It
// returns nil when stdin ends.
func Run(p sdk.Plugin) error {
	return Serve(context.Background(), p, os.Stdin, os.Stdout)
}

// Serve serves p, reading requests from r and writing replies to w, until
// r ends or ctx is done. It returns nil when r ends, and ctx's error when
// ctx is done first. Serve closes r and w if they are io.Closers.
func Serve(ctx context.Context, p sdk.Plugin, r io.Reader, w io.Writer) error {
	in := &gatedReader{r: r, open: make(chan struct{}), ended: make(chan struct{})}
	peer := rpc.NewPeer(in, w)
	s := &server{plugin: p, manifest: p.Manifest()}
	s.host = &host{peer: peer, owned: map[string]bool{}}

	// Register runs before the first request is read, so register only
	// returns what it recorded.
	s.reg, s.handlers, s.regErr = record(p, s.host)

	peer.Handle("initialize", s.initialize)
	peer.Handle("register", s.register)
	peer.Handle("slot.call", s.slotCall)
	close(in.open)

	select {
	case <-in.ended:
		_ = peer.Close()
		return nil
	case <-ctx.Done():
		_ = peer.Close()
		return ctx.Err()
	}
}

// gatedReader holds the first Read until the handlers are in place, and
// reports when the stream ends.
type gatedReader struct {
	r     io.Reader
	open  chan struct{}
	ended chan struct{}
	once  sync.Once
}

func (g *gatedReader) Read(b []byte) (int, error) {
	<-g.open
	n, err := g.r.Read(b)
	if err != nil {
		g.once.Do(func() { close(g.ended) })
	}
	return n, err
}

// Close closes the underlying reader, so a closing peer unblocks a pending
// Read.
func (g *gatedReader) Close() error {
	if c, ok := g.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

type server struct {
	plugin   sdk.Plugin
	manifest sdk.Manifest
	host     *host

	reg      wire.Registration
	handlers map[string]sdk.Handler
	regErr   error

	mu          sync.Mutex
	initialized bool
}

func fail(code wire.ErrorCode, msg string) error { return &rpc.Error{Code: code, Message: msg} }

// decodeParams decodes a by-name params object into v strictly: it refuses
// unknown fields, trailing data and absent params.
func decodeParams(raw json.RawMessage, v any) error {
	if raw == nil {
		return errors.New("no params")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func (s *server) initialize(_ context.Context, raw json.RawMessage) (any, error) {
	var params struct {
		Schema *wire.SchemaVersion `json:"schema"`
	}
	if err := decodeParams(raw, &params); err != nil || params.Schema == nil {
		return nil, fail(wire.ErrorCodeInvalidRequest, "initialize needs exactly a schema")
	}
	if params.Schema.Validate() != nil {
		return nil, fail(wire.ErrorCodeInvalidRequest, "unsupported schema version")
	}
	if s.manifest.Validate() != nil || s.manifest.ID.Validate() != nil || s.manifest.Schema != wire.SchemaVersionValue {
		return nil, fail(wire.ErrorCodeInternal, "plugin manifest is invalid")
	}
	s.mu.Lock()
	s.initialized = true
	s.mu.Unlock()
	return s.manifest, nil
}

func (s *server) ready() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized {
		return fail(wire.ErrorCodeInvalidRequest, "call initialize first")
	}
	return nil
}

func (s *server) register(_ context.Context, raw json.RawMessage) (any, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if raw != nil {
		var none struct{}
		if decodeParams(raw, &none) != nil {
			return nil, fail(wire.ErrorCodeInvalidRequest, "register takes no params")
		}
	}
	if s.regErr != nil {
		return nil, fail(wire.ErrorCodeInternal, "plugin registration failed")
	}
	return s.reg, nil
}

// slotCallParams are the params of slot.call. Every field but Plugin is
// required, so each is a pointer.
type slotCallParams struct {
	Slot       *wire.SlotID     `json:"slot"`
	Method     *wire.MethodName `json:"method"`
	Labels     *wire.Labels     `json:"labels"`
	DeadlineMS *wire.DeadlineMS `json:"deadline_ms"`
	Plugin     *wire.PluginID   `json:"plugin"`
	Params     json.RawMessage  `json:"params"`
}

func (p slotCallParams) valid() bool {
	if p.Slot == nil || p.Method == nil || p.Labels == nil || p.DeadlineMS == nil || p.Params == nil {
		return false
	}
	if p.Slot.Validate() != nil || p.Method.Validate() != nil || p.Labels.Validate() != nil || p.DeadlineMS.Validate() != nil {
		return false
	}
	return p.Plugin == nil || p.Plugin.Validate() == nil
}

func (s *server) slotCall(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	var params slotCallParams
	if err := decodeParams(raw, &params); err != nil || !params.valid() {
		return nil, fail(wire.ErrorCodeInvalidRequest, "invalid slot.call params")
	}
	if params.Plugin != nil && *params.Plugin != s.manifest.ID {
		return nil, fail(wire.ErrorCodeUnknownSlot, "the call names another plugin")
	}
	h, ok := s.handlers[string(*params.Slot)]
	if !ok || s.regErr != nil {
		return nil, fail(wire.ErrorCodeUnknownSlot, "the plugin does not contribute to the slot")
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(*params.DeadlineMS)*time.Millisecond)
	defer cancel()
	rep, err := h(ctx, sdk.Envelope{Method: string(*params.Method), Params: params.Params})
	if err != nil {
		return nil, callFailure(ctx, err)
	}
	value, err := json.Marshal(rep)
	if err != nil {
		return nil, fail(wire.ErrorCodeInvalidReply, "reply does not encode")
	}
	return wire.SlotReplies{Replies: []wire.SlotReply{{Plugin: s.manifest.ID, Value: value}}}, nil
}

// callFailure maps a contribution's error to a code with a fixed message:
// the adapter's and the implementation's text may repeat the request.
func callFailure(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, sdk.ErrInvalidRequest):
		return fail(wire.ErrorCodeInvalidRequest, "request failed the contract")
	case errors.Is(err, sdk.ErrUnknownMethod):
		return fail(wire.ErrorCodeUnknownMethod, "the contract has no such method")
	case errors.Is(err, sdk.ErrInvalidReply):
		return fail(wire.ErrorCodeInvalidReply, "reply failed the contract")
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fail(wire.ErrorCodeDeadline, "deadline passed")
	}
	return fail(wire.ErrorCodeInternal, "contribution failed")
}

// recorder is the Registrar Serve passes to Register. It records the
// registration and the handler of each contributed slot.
type recorder struct {
	host     *host
	reg      wire.Registration
	handlers map[string]sdk.Handler
}

func record(p sdk.Plugin, h *host) (wire.Registration, map[string]sdk.Handler, error) {
	r := &recorder{host: h, handlers: map[string]sdk.Handler{}}
	if err := p.Register(r); err != nil {
		return wire.Registration{}, nil, err
	}
	if err := r.reg.Validate(); err != nil {
		return wire.Registration{}, nil, err
	}
	return r.reg, r.handlers, nil
}

func (r *recorder) Host() sdk.Host { return r.host }

func (r *recorder) Declare(d sdk.Declaration) error {
	if err := d.SlotSpec.Validate(); err != nil {
		return fmt.Errorf("serve: declare %q: %w", d.ID, err)
	}
	for _, s := range r.reg.Slots {
		if s.ID == d.ID {
			return fmt.Errorf("serve: slot %q declared twice", d.ID)
		}
	}
	r.reg.Slots = append(r.reg.Slots, d.SlotSpec)
	r.host.owned[string(d.ID)] = true
	return nil
}

// Contribute records a contribution. slot.call names only the slot, so a
// plugin may contribute to a slot once.
func (r *recorder) Contribute(c sdk.Contribution) error {
	if err := c.Contribution.Validate(); err != nil {
		return fmt.Errorf("serve: contribute to %q: %w", c.Slot, err)
	}
	if c.Handler == nil {
		return fmt.Errorf("serve: contribution to %q has no handler", c.Slot)
	}
	if _, ok := r.handlers[string(c.Slot)]; ok {
		return fmt.Errorf("serve: second contribution to %q", c.Slot)
	}
	r.reg.Contributions = append(r.reg.Contributions, c.Contribution)
	r.handlers[string(c.Slot)] = c.Handler
	return nil
}
