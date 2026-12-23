// Package testkit tests Harness Router plugins in process. NewHost gives a
// plugin a fake host and broker; RunConformance runs the shared
// conformance vectors against the plugin's contributions.
//
// The fake broker checks data labels with the kernel's shared table
// (Holds, which answers for a private-tier plugin). It runs handlers in
// the calling goroutine and does not track nesting depth or deadlines:
// those stay the kernel broker's job.
package testkit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/data/datav1"
	"github.com/ryanhelms/harness-router/sdk/go/labels"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// Errors of the fake host and broker. Match them with errors.Is.
var (
	// ErrLabelDenied: the caller or a contributor lacks the grant, or the
	// locality, for a label the call carries.
	ErrLabelDenied = errors.New("testkit: label not granted")
	// ErrCaller: the plugin called a slot it does not own.
	ErrCaller = errors.New("testkit: caller may not call this slot")
	// ErrUnknownSlot: no slot with that ID was declared.
	ErrUnknownSlot = errors.New("testkit: unknown slot")
	// ErrNoContributor: CallPlugin named a plugin that does not contribute
	// to the slot.
	ErrNoContributor = errors.New("testkit: plugin does not contribute to this slot")
	// ErrPanic: a handler panicked.
	ErrPanic = errors.New("testkit: handler panicked")
	// ErrGrant: the plugin lacks the grant a host method needs.
	ErrGrant = errors.New("testkit: grant missing")
	// ErrDeclare: the plugin declared a slot it may not declare.
	ErrDeclare = errors.New("testkit: invalid slot declaration")
)

// Grants that cover labels, as the kernel names them.
const (
	PromptRead    = labels.PromptRead
	PromptPrivate = labels.PromptPrivate
	WorkspaceRead = labels.WorkspaceRead
)

// Holds reports whether a private-tier plugin with these grants and
// locality may receive or pass data with label l. It reads the shared
// label table the kernel broker follows: each label needs its grant, and
// private data also needs local-verified locality, so it reaches only code
// that cannot send it off the machine. HoldsTier answers for any tier.
func Holds(grants []wire.Grant, loc wire.Locality, l sdk.Label) bool {
	return labels.Holds(wire.TierPrivate, grants, loc, l)
}

// HoldsTier reports whether a plugin of this tier, with these grants and
// locality, may receive or pass data with label l, as the shared label
// table says. The third-party tier never holds private.
func HoldsTier(tier wire.Tier, grants []wire.Grant, loc wire.Locality, l sdk.Label) bool {
	return labels.Holds(tier, grants, loc, l)
}

func holdsAll(grants []wire.Grant, loc wire.Locality, ls []sdk.Label) (sdk.Label, bool) {
	for _, l := range ls {
		if !Holds(grants, loc, l) {
			return l, false
		}
	}
	return "", true
}

// Option configures a fake host.
type Option func(*Host)

// Grants sets the grants the loader gives the plugin. The default is none.
func Grants(gs ...wire.Grant) Option {
	return func(h *Host) { h.grants = append([]wire.Grant(nil), gs...) }
}

// Locality sets the plugin's locality. The default is network.
func Locality(l wire.Locality) Option {
	return func(h *Host) { h.locality = l }
}

// Settings sets the plugin's settings, as JSON, for Config().Decode.
func Settings(raw json.RawMessage) Option {
	return func(h *Host) { h.settings = append(json.RawMessage(nil), raw...) }
}

// PluginID sets the plugin's ID before Register sets it from the
// manifest. The default is "plugin".
func PluginID(id string) Option {
	return func(h *Host) { h.id = id }
}

// Contributor is a fake contribution from another plugin, for a slot the
// plugin under test declares.
type Contributor struct {
	Plugin   string
	Grants   []wire.Grant
	Locality wire.Locality // empty means network
	Handler  sdk.Handler
}

// Host is a fake host. It is the plugin's Registrar and its sdk.Host: it
// records what Register declares and contributes, and serves the plugin's
// later calls in memory. It is safe for concurrent use.
type Host struct {
	grants   []wire.Grant
	locality wire.Locality
	settings json.RawMessage
	dir      string

	mu       sync.Mutex
	id       string
	decls    []sdk.Declaration
	contribs []sdk.Contribution
	slots    map[string]*fakeSlot
	events   []datav1.Event
	state    map[string][]byte
}

type fakeSlot struct {
	decl         *sdk.Declaration // nil: not declared by the plugin
	contributors []Contributor
}

var (
	_ sdk.Registrar = (*Host)(nil)
	_ sdk.Host      = (*Host)(nil)
)

// NewHost returns a fake host for one plugin. Its Dir is a fresh
// t.TempDir().
func NewHost(t testing.TB, opts ...Option) *Host {
	t.Helper()
	h := &Host{
		id:       "plugin",
		locality: wire.LocalityNetwork,
		dir:      t.TempDir(),
		slots:    map[string]*fakeSlot{},
		state:    map[string][]byte{},
	}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Register checks p's manifest, takes the plugin's ID from it and runs
// p.Register against the host.
func (h *Host) Register(p sdk.Plugin) error {
	m := p.Manifest()
	if err := m.Validate(); err != nil {
		return fmt.Errorf("testkit: manifest: %w", err)
	}
	h.mu.Lock()
	h.id = string(m.ID)
	h.mu.Unlock()
	return p.Register(h)
}

// ID returns the plugin's ID.
func (h *Host) ID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.id
}

// Declarations returns the slots the plugin declared, in order.
func (h *Host) Declarations() []sdk.Declaration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.decls)
}

// Contributions returns the plugin's contributions, in order.
func (h *Host) Contributions() []sdk.Contribution {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.contribs)
}

// Events returns the events the plugin recorded, in order.
func (h *Host) Events() []datav1.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

// AddContributor adds a fake contribution from another plugin to slot,
// after any already there. The broker delivers to it as the kernel would.
func (h *Host) AddContributor(slot string, c Contributor) {
	if c.Locality == "" {
		c.Locality = wire.LocalityNetwork
	}
	c.Grants = slices.Clone(c.Grants)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.slot(slot).contributors = append(h.slot(slot).contributors, c)
}

// slot returns the slot's record, creating it. The caller holds h.mu.
func (h *Host) slot(id string) *fakeSlot {
	s, ok := h.slots[id]
	if !ok {
		s = &fakeSlot{}
		h.slots[id] = s
	}
	return s
}

// Host returns h: the fake host is also the plugin's sdk.Host.
func (h *Host) Host() sdk.Host { return h }

// Declare records a slot. Like the kernel, it refuses a slot whose ID is
// not prefixed by the plugin's ID, and a second slot with the same ID.
func (h *Host) Declare(d sdk.Declaration) error {
	if err := d.SlotSpec.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrDeclare, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	id := string(d.ID)
	if owner, _, _ := strings.Cut(id, "."); owner != h.id {
		return fmt.Errorf("%w: %s is not prefixed by %s", ErrDeclare, id, h.id)
	}
	s := h.slot(id)
	if s.decl != nil {
		return fmt.Errorf("%w: %s declared twice", ErrDeclare, id)
	}
	d.Labels = slices.Clone(d.Labels)
	s.decl = &d
	h.decls = append(h.decls, d)
	return nil
}

// Contribute records a contribution. A contribution to one of the
// plugin's own slots also joins that slot's contributors, with the
// plugin's grants and locality.
func (h *Host) Contribute(c sdk.Contribution) error {
	if err := c.Contribution.Validate(); err != nil {
		return fmt.Errorf("testkit: contribution: %w", err)
	}
	if c.Handler == nil {
		return errors.New("testkit: contribution has no handler")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.contribs = append(h.contribs, c)
	s := h.slot(string(c.Slot))
	s.contributors = append(s.contributors, Contributor{
		Plugin: h.id, Grants: slices.Clone(h.grants), Locality: h.locality, Handler: c.Handler,
	})
	return nil
}

// Config returns the plugin's settings view.
func (h *Host) Config() sdk.Config { return config{raw: h.settings} }

type config struct{ raw json.RawMessage }

// Decode decodes the settings into v strictly: unknown keys fail.
func (c config) Decode(v any) error {
	if len(c.raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(c.raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("testkit: settings: %w", err)
	}
	return nil
}

// Broker returns a client that calls slots as the plugin.
func (h *Host) Broker() sdk.Broker { return broker{h: h} }

// Record keeps event; Events returns it.
func (h *Host) Record(ctx context.Context, event datav1.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
	return nil
}

// Workspace resolves cwd without touching the file system: it cleans the
// path and derives a stable ID from it. It needs workspace.read.
func (h *Host) Workspace(cwd string) (sdk.Workspace, error) {
	if !slices.Contains(h.grants, WorkspaceRead) {
		return sdk.Workspace{}, fmt.Errorf("%w: workspace.read", ErrGrant)
	}
	if !filepath.IsAbs(cwd) {
		return sdk.Workspace{}, fmt.Errorf("testkit: workspace %q is not absolute", cwd)
	}
	cwd = filepath.Clean(cwd)
	sum := sha256.Sum256([]byte(cwd))
	return sdk.Workspace{ID: "ws-" + hex.EncodeToString(sum[:8]), Cwd: cwd}, nil
}

// State returns the plugin's in-memory key-value store.
func (h *Host) State() sdk.State { return state{h: h} }

// Dir returns the plugin's data directory, a fresh temporary directory.
func (h *Host) Dir() string { return h.dir }

type state struct{ h *Host }

func (s state) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := sdk.CheckStateKey(key); err != nil {
		return nil, false, err
	}
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	v, ok := s.h.state[key]
	return bytes.Clone(v), ok, nil
}

func (s state) Put(ctx context.Context, key string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sdk.CheckStateKey(key); err != nil {
		return err
	}
	if err := sdk.CheckStateValue(value); err != nil {
		return err
	}
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	if value == nil {
		value = []byte{}
	}
	s.h.state[key] = bytes.Clone(value)
	return nil
}

func (s state) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sdk.CheckStateKey(key); err != nil {
		return err
	}
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	delete(s.h.state, key)
	return nil
}

// broker is the fake broker. It applies the kernel's call-level checks:
// the plugin must own the slot, the slot must be declared, and the plugin
// must hold every label the call carries. A contributor that does not hold
// them all is skipped with ErrLabelDenied and never sees the request.
type broker struct{ h *Host }

type checked struct {
	slot    string
	carried []sdk.Label
	check   func(any) error
	cs      []Contributor
}

func (b broker) Call(ctx context.Context, slot string, labels []sdk.Label, env sdk.Envelope) ([]sdk.Reply, error) {
	c, err := b.check(slot, labels)
	if err != nil {
		return nil, err
	}
	replies := make([]sdk.Reply, len(c.cs))
	for i, con := range c.cs {
		replies[i] = c.deliver(ctx, con, env)
	}
	return replies, nil
}

func (b broker) CallPlugin(ctx context.Context, slot, plugin string, labels []sdk.Label, env sdk.Envelope) (sdk.Reply, error) {
	c, err := b.check(slot, labels)
	if err != nil {
		return sdk.Reply{}, err
	}
	for _, con := range c.cs {
		if con.Plugin == plugin {
			return c.deliver(ctx, con, env), nil
		}
	}
	return sdk.Reply{}, fmt.Errorf("%w: %s in %s", ErrNoContributor, plugin, slot)
}

func (b broker) check(slot string, labels []sdk.Label) (*checked, error) {
	h := b.h
	h.mu.Lock()
	defer h.mu.Unlock()
	if owner, _, _ := strings.Cut(slot, "."); owner != h.id {
		return nil, fmt.Errorf("%w: %s does not own %s", ErrCaller, h.id, slot)
	}
	s, ok := h.slots[slot]
	if !ok || s.decl == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownSlot, slot)
	}
	carried := union(s.decl.Labels, labels)
	if l, ok := holdsAll(h.grants, h.locality, carried); !ok {
		return nil, fmt.Errorf("%w: caller %s does not hold %s", ErrLabelDenied, h.id, l)
	}
	return &checked{slot: slot, carried: carried, check: s.decl.ValidateReply, cs: slices.Clone(s.contributors)}, nil
}

func (c *checked) deliver(ctx context.Context, con Contributor, env sdk.Envelope) sdk.Reply {
	r := sdk.Reply{Plugin: con.Plugin}
	if l, ok := holdsAll(con.Grants, con.Locality, c.carried); !ok {
		r.Err = fmt.Errorf("%w: %s does not hold %s for %s", ErrLabelDenied, con.Plugin, l, c.slot)
		return r
	}
	if err := ctx.Err(); err != nil {
		r.Err = err
		return r
	}
	v, err := invoke(ctx, con.Handler, env)
	if err != nil {
		r.Err = fmt.Errorf("testkit: %s in %s: %w", con.Plugin, c.slot, err)
		return r
	}
	if c.check != nil {
		if err := c.check(v); err != nil {
			r.Err = fmt.Errorf("testkit: %s in %s: %w", con.Plugin, c.slot, err)
			return r
		}
	}
	r.Value = v
	return r
}

// invoke calls h and turns a panic into ErrPanic.
func invoke(ctx context.Context, h sdk.Handler, env sdk.Envelope) (v any, err error) {
	defer func() {
		if p := recover(); p != nil {
			v, err = nil, fmt.Errorf("%w: %v", ErrPanic, p)
		}
	}()
	return h(ctx, env)
}

// union returns the distinct labels of all lists, in first-seen order.
func union(lists ...[]sdk.Label) []sdk.Label {
	var out []sdk.Label
	for _, ls := range lists {
		for _, l := range ls {
			if !slices.Contains(out, l) {
				out = append(out, l)
			}
		}
	}
	return out
}
