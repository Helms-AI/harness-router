// Package loader turns the composition root's list of linked plugins into
// a resolved slot registry, a broker and one broker.Client per plugin.
//
// The loader, not the plugin, sets each plugin's tier, grants, locality and
// contribution order. A plugin registers through a Registrar, which takes
// only slot specs and contribution values. Only cmd builds entries: a
// LocalVerified locality or a grant in an entry is an assertion by linked-in
// first-party code, not a check. Plan D replaces it with sandbox
// verification. LocalVerified never opens private data to the third-party
// tier: the loader refuses prompt.private in a third-party entry, and the
// broker refuses the private label to that tier whatever its grants and
// locality.
package loader

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/kernel/broker"
	"github.com/ryanhelms/harness-router/internal/kernel/slots"
)

// ErrClosed is returned by a Registrar used after Load has finished.
var ErrClosed = errors.New("loader: registration is closed")

// internalGrants are the grants every internal plugin holds.
var internalGrants = []slots.Grant{broker.PromptRead, broker.PromptPrivate, broker.WorkspaceRead}

// knownGrants are the grants an entry may list.
var knownGrants = []slots.Grant{broker.PromptRead, broker.PromptPrivate, broker.WorkspaceRead}

// Entry is one linked plugin, as the composition root describes it.
//
// An entry whose ID is slots.Kernel registers the kernel's own slots and
// contributions. It must be Internal; its grants, locality and requires are
// ignored, because the kernel holds every label.
type Entry struct {
	ID   string
	Tier slots.Tier
	// Grants are given exactly to a private or third-party plugin. An
	// internal plugin always holds prompt.read, prompt.private and
	// workspace.read.
	Grants []slots.Grant
	// Locality is used as given for a private plugin. An internal plugin is
	// always LocalVerified; a third-party plugin may not claim it.
	Locality slots.Locality
	// Requires lists plugin IDs whose slots this plugin contributes to.
	Requires []string
	// Dir is a legacy data directory for the plugin. Empty means the host
	// chooses the default.
	Dir string
	// EvalFS holds the plugin's evaluation sets: eval/<work-type>.jsonl and
	// eval/rules.jsonl, in the router.Fixture format. Nil means none. The
	// router reads only those files and refuses a symlink among them.
	EvalFS fs.FS
	// Register declares the plugin's slots and adds its contributions.
	Register func(*Registrar) error
}

// Option changes how Load builds the broker.
type Option func(*options)

type options struct {
	onSpan func(broker.Span)
}

// WithSpans passes onSpan to broker.New: it receives every span,
// asynchronously, after the call that made it.
func WithSpans(onSpan func(broker.Span)) Option {
	return func(o *options) { o.onSpan = onSpan }
}

// Registrar records one plugin's slot declarations and contributions while
// its Register runs. Load applies them after every plugin has registered,
// so entries may come in any order. A Registrar has no way to set order,
// tier, grants or locality.
type Registrar struct {
	plugin string
	dir    string
	client *broker.Client

	mu       sync.Mutex
	closed   bool
	declares []func(*slots.Registry) error
	adds     []pendingAdd
}

type pendingAdd struct {
	slotID string
	value  any
}

// Plugin returns the ID of the plugin registering.
func (r *Registrar) Plugin() string { return r.plugin }

// Dir returns the entry's legacy data directory, or "".
func (r *Registrar) Dir() string { return r.dir }

// Client returns the plugin's broker client. It calls as this plugin only,
// and its calls reach contributors once Load has resolved the registry.
func (r *Registrar) Client() *broker.Client { return r.client }

// Declare records a slot owned by r's plugin whose contributions have type
// T. Brokered slots use Declare[broker.Handler]. The slot ID must start
// with "<plugin>."; Load reports a wrong one.
func Declare[T any](r *Registrar, spec slots.SlotSpec) error {
	owner := r.plugin
	return r.record(func() {
		r.declares = append(r.declares, func(reg *slots.Registry) error {
			return slots.Declare[T](reg, owner, spec)
		})
	})
}

// Contribute records value as r's plugin's contribution to slotID. The
// loader assigns its order from plugins.order and list position.
func (r *Registrar) Contribute(slotID string, value any) error {
	return r.record(func() {
		r.adds = append(r.adds, pendingAdd{slotID: slotID, value: value})
	})
}

func (r *Registrar) record(f func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return fmt.Errorf("%w: %s", ErrClosed, r.plugin)
	}
	f()
	return nil
}

func (r *Registrar) close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// Loaded is the result of Load. The composition root owns it and calls
// Close at shutdown.
type Loaded struct {
	Registry *slots.Registry
	// Broker is for the composition root only; plugins get a Client.
	Broker *broker.Broker
	// Disabled lists linked plugins turned off by plugins.disabled, in
	// entry order.
	Disabled []string
	// Lost lists contributions dropped because their slot's owner is
	// disabled, for doctor.
	Lost []slots.Contribution

	clients map[string]*broker.Client
	dirs    map[string]string
}

// Client returns the broker client of an enabled linked plugin or the
// kernel.
func (l *Loaded) Client(id string) (*broker.Client, bool) {
	c, ok := l.clients[id]
	return c, ok
}

// Dir returns the legacy data directory an entry named, or "".
func (l *Loaded) Dir(id string) (string, bool) {
	d, ok := l.dirs[id]
	return d, ok
}

// Close stops the broker's span delivery. It is safe to call more than
// once.
func (l *Loaded) Close() {
	if l != nil && l.Broker != nil {
		l.Broker.Close()
	}
}

// Load adds every entry to a new registry, runs each Register, applies the
// declarations and then the contributions with configured order, and
// resolves with settings.Disabled. Disabled plugins still register, so
// contributions to their slots can be reported in Loaded.Lost.
func Load(entries []Entry, settings config.Plugins, opts ...Option) (*Loaded, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if err := checkEntries(entries); err != nil {
		return nil, err
	}

	reg := slots.New()
	for _, e := range entries {
		if e.ID == slots.Kernel {
			continue
		}
		grants, loc := slices.Clone(e.Grants), e.Locality
		if e.Tier == slots.Internal {
			grants, loc = withInternalGrants(e.Grants), slots.LocalVerified
		}
		p := slots.Plugin{ID: e.ID, Tier: e.Tier, Grants: grants, Locality: loc, Requires: slices.Clone(e.Requires)}
		if err := reg.AddPlugin(p); err != nil {
			return nil, fmt.Errorf("loader: %w", err)
		}
	}

	b := broker.New(reg, o.onSpan)
	l, err := build(entries, settings, reg, b)
	if err != nil {
		b.Close()
		return nil, err
	}
	return l, nil
}

func build(entries []Entry, settings config.Plugins, reg *slots.Registry, b *broker.Broker) (*Loaded, error) {
	rs := make([]*Registrar, len(entries))
	for i, e := range entries {
		rs[i] = &Registrar{plugin: e.ID, dir: e.Dir, client: b.For(e.ID)}
	}
	defer func() {
		for _, r := range rs {
			r.close()
		}
	}()
	for i, e := range entries {
		if err := register(e, rs[i]); err != nil {
			return nil, err
		}
	}
	for _, r := range rs {
		r.close()
	}

	for _, r := range rs {
		for _, d := range r.declares {
			if err := d(reg); err != nil {
				return nil, fmt.Errorf("loader: %s: %w", r.plugin, err)
			}
		}
	}
	for _, a := range ordered(rs, settings.Order) {
		if err := reg.Contribute(a.plugin, a.slotID, a.order, a.value); err != nil {
			return nil, fmt.Errorf("loader: %s: %w", a.plugin, err)
		}
	}

	lost, err := reg.Resolve(settings.Disabled)
	if err != nil {
		return nil, fmt.Errorf("loader: %w", err)
	}

	l := &Loaded{
		Registry: reg,
		Broker:   b,
		Lost:     lost,
		clients:  map[string]*broker.Client{slots.Kernel: b.For(slots.Kernel)},
		dirs:     map[string]string{},
	}
	for i, e := range entries {
		l.dirs[e.ID] = e.Dir
		if slices.Contains(settings.Disabled, e.ID) {
			l.Disabled = append(l.Disabled, e.ID)
			continue
		}
		l.clients[e.ID] = rs[i].client
	}
	return l, nil
}

// register runs one entry's Register and turns a panic into an error.
func register(e Entry, r *Registrar) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("loader: %s: Register panicked: %v", e.ID, p)
		}
	}()
	if err := e.Register(r); err != nil {
		return fmt.Errorf("loader: %s: %w", e.ID, err)
	}
	return nil
}

// orderedAdd is a contribution with its loader-assigned order.
type orderedAdd struct {
	plugin string
	slotID string
	order  int
	value  any
}

// ordered assigns each contribution its order within its slot: plugins
// listed in order[slot] first, in that order; then the rest in entry
// order; a plugin's own contributions in the order it made them. Orders
// within a slot are distinct, so Resolve sees no tie. Contributions come
// back in entry order.
func ordered(rs []*Registrar, order map[string][]string) []orderedAdd {
	type key struct{ rank, entry, seq int }
	type item struct {
		key key
		add *orderedAdd
	}
	var out []orderedAdd
	for _, r := range rs {
		for _, a := range r.adds {
			out = append(out, orderedAdd{plugin: r.plugin, slotID: a.slotID, value: a.value})
		}
	}
	bySlot := map[string][]item{}
	n := 0
	for entry, r := range rs {
		for seq := range r.adds {
			a := &out[n]
			n++
			listed := order[a.slotID]
			rank := slices.Index(listed, r.plugin)
			if rank < 0 {
				rank = len(listed)
			}
			bySlot[a.slotID] = append(bySlot[a.slotID], item{key{rank, entry, seq}, a})
		}
	}
	for _, items := range bySlot {
		slices.SortFunc(items, func(x, y item) int {
			return cmp.Or(cmp.Compare(x.key.rank, y.key.rank), cmp.Compare(x.key.entry, y.key.entry), cmp.Compare(x.key.seq, y.key.seq))
		})
		for i, it := range items {
			it.add.order = i
		}
	}
	return out
}

// checkEntries rejects entries the registry would not catch: a missing
// Register, a duplicate ID, a kernel entry that is not internal, an unknown
// grant, and a third-party plugin that claims LocalVerified.
func checkEntries(entries []Entry) error {
	seen := map[string]bool{}
	for _, e := range entries {
		switch {
		case e.Register == nil:
			return fmt.Errorf("loader: %s has no Register", e.ID)
		case seen[e.ID]:
			return fmt.Errorf("loader: %w: plugin %s", slots.ErrDuplicate, e.ID)
		case e.ID == slots.Kernel && e.Tier != slots.Internal:
			return fmt.Errorf("loader: %w: the kernel entry must be %s", slots.ErrTier, slots.Internal)
		case e.Tier == slots.ThirdParty && e.Locality == slots.LocalVerified:
			return fmt.Errorf("loader: third-party plugin %s cannot be LocalVerified without sandbox verification", e.ID)
		}
		seen[e.ID] = true
		for _, g := range e.Grants {
			if !slices.Contains(knownGrants, g) {
				return fmt.Errorf("loader: %s: unknown grant %q", e.ID, g)
			}
			if e.Tier == slots.ThirdParty && g == broker.PromptPrivate {
				return fmt.Errorf("loader: third-party plugin %s cannot hold %s", e.ID, g)
			}
		}
	}
	return nil
}

// withInternalGrants returns listed plus every internal grant, sorted and
// without duplicates.
func withInternalGrants(listed []slots.Grant) []slots.Grant {
	gs := append(slices.Clone(internalGrants), listed...)
	slices.Sort(gs)
	return slices.Compact(gs)
}
