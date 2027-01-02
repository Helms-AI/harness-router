package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ryanhelms/harness-router/internal/config"
	"github.com/ryanhelms/harness-router/internal/ingress"
	"github.com/ryanhelms/harness-router/internal/kernel/host"
	"github.com/ryanhelms/harness-router/internal/kernel/kernelslots"
	"github.com/ryanhelms/harness-router/internal/kernel/loader"
	"github.com/ryanhelms/harness-router/internal/kernel/slots"
	"github.com/ryanhelms/harness-router/internal/router"
	"github.com/ryanhelms/harness-router/internal/telemetry"
	"github.com/ryanhelms/harness-router/sdk/go/contract/voterv1"
)

// errNoBackend stops startup when no internal plugin provides
// kernel.config.backend.
var errNoBackend = errors.New("no configuration backend: nothing provides " + kernelslots.ConfigBackend)

// linkedPlugin is one plugin linked into this binary: its loader entry
// and, for a plugin that adds to the composition, its link.
type linkedPlugin struct {
	loader.Entry
	// link, if set, runs after the plugins load and the generators are
	// selected, with whether plugins: left the plugin enabled.
	link func(c *composed, enabled bool) (pluginLink, error)
}

// pluginLink is what a linked plugin adds to a composition.
type pluginLink struct {
	// serve, if set, gives the server the plugin's services.
	serve func(s *ingress.Server)
	// close, if set, undoes the link at shutdown.
	close func()
}

// linkers are the optional plugins linked into this binary. Each build-tagged
// plugins_<id>.go file adds its own in init.
var linkers []func(home string) linkedPlugin

// kernelEntry is the kernel's loader entry. It declares the kernel slot
// table and contributes backend to kernel.config.backend; a nil backend
// contributes nothing.
func kernelEntry(backend config.Backend) loader.Entry {
	return loader.Entry{ID: slots.Kernel, Tier: slots.Internal, Register: func(r *loader.Registrar) error {
		if err := kernelslots.Declare(r); err != nil {
			return err
		}
		if backend == nil {
			return nil
		}
		return r.Contribute(kernelslots.ConfigBackend, backend)
	}}
}

// linkedPlugins returns every plugin linked into this binary, kernel first,
// then the built-in generators and the optional plugins. Until Plan E the
// file backend is the only kernel.config.backend provider. Tests replace
// it.
var linkedPlugins = func(home string) []linkedPlugin {
	out := []linkedPlugin{{Entry: kernelEntry(config.FileBackend(home))}}
	for _, e := range ingress.GeneratorEntries() {
		out = append(out, linkedPlugin{Entry: e})
	}
	for _, link := range linkers {
		out = append(out, link(home))
	}
	return out
}

// composed is what the composition root builds before it serves: the
// decoded store, the loaded plugins, the generator selected for each
// capability, the plugin serving each plugin operation group and the
// plugins' links. Close it at shutdown.
type composed struct {
	store      *config.Store
	loaded     *loader.Loaded
	generators *ingress.Generators
	operations *ingress.Operations
	plugins    config.Plugins // the plugins: settings Load used
	links      []pluginLink
	// shadow runs the non-internal voters in shadow mode; nil when none
	// is loaded.
	shadow *router.ShadowRunner
}

// Close stops the shadow runner, whose calls use the broker, undoes the
// plugins' links, last first, and stops the loaded plugins' broker.
func (c *composed) Close() {
	if c.shadow != nil {
		c.shadow.Close()
	}
	for i := len(c.links) - 1; i >= 0; i-- {
		if c.links[i].close != nil {
			c.links[i].close()
		}
	}
	c.links = nil
	c.loaded.Close()
}

// server returns an ingress server that calls the selected generators and
// operations and uses the linked plugins' services.
func (c *composed) server(home, token string, log *telemetry.Store) *ingress.Server {
	s := ingress.New(c.store, home, token, log)
	s.UseGenerators(c.generators)
	s.UseOperations(c.operations)
	if c.shadow != nil {
		s.Engine.UseShadow(c.shadow)
	}
	for _, l := range c.links {
		if l.serve != nil {
			l.serve(s)
		}
	}
	return s
}

// compose runs the startup order: select the policy backend from internal
// contributions only, read plugins: through it, load the plugins with those
// settings, then decode the full policy. Any failure stops startup, so the
// router never routes without a backend.
func compose(ctx context.Context, home string, linked []linkedPlugin) (*composed, error) {
	entries := make([]loader.Entry, len(linked))
	for i, p := range linked {
		entries[i] = p.Entry
	}
	backend, err := selectBackend(entries)
	if err != nil {
		return nil, err
	}
	settings, err := readPluginSettings(ctx, backend)
	if err != nil {
		return nil, err
	}
	loaded, err := loader.Load(entries, settings)
	if err != nil {
		return nil, err
	}
	c := &composed{loaded: loaded, plugins: settings}
	if c.generators, err = ingress.SelectGenerators(loaded); err != nil {
		loaded.Close()
		return nil, err
	}
	if c.operations, err = ingress.SelectOperations(loaded); err != nil {
		loaded.Close()
		return nil, err
	}
	if voters := shadowVoters(ctx, loaded); len(voters) > 0 {
		c.shadow = router.NewShadowRunner(voters, nil)
	}
	for _, p := range linked {
		if p.link == nil {
			continue
		}
		l, err := p.link(c, !slices.Contains(loaded.Disabled, p.ID))
		if err != nil {
			c.Close()
			return nil, err
		}
		c.links = append(c.links, l)
	}
	// The Store reads through FileBackend(home): config.Store cannot take
	// another backend yet. The file backend is the only provider until
	// Plan E, which must hand the selected backend to the Store.
	if c.store, err = load(home); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// selectBackend loads only the internal entries, with no settings, and
// returns the one kernel.config.backend provider. The slot is Replace with
// minimum tier internal, so a second or non-internal provider fails here.
// Registering twice is safe because Register starts nothing.
func selectBackend(entries []loader.Entry) (config.Backend, error) {
	var internal []loader.Entry
	for _, e := range entries {
		if e.Tier == slots.Internal {
			internal = append(internal, e)
		}
	}
	l, err := loader.Load(internal, config.Plugins{})
	if err != nil {
		return nil, err
	}
	defer l.Close()
	providers := slots.Get[config.Backend](l.Registry, kernelslots.ConfigBackend)
	if len(providers) == 0 {
		return nil, errNoBackend
	}
	return providers[0], nil
}

// readPluginSettings reads the plugins: section through the backend,
// exactly as Store.Reload reads the policy: without a transaction, so
// startup never takes decision-setup.lock or creates files, and setup may
// hold the lock while the daemon starts. A missing policy gives no
// settings; the full decode then fails as it always has. Any other read
// error stops startup.
func readPluginSettings(ctx context.Context, b config.Backend) (config.Plugins, error) {
	doc, err := b.Read(ctx, config.PolicyKey)
	if errors.Is(err, config.ErrNotFound) {
		return config.Plugins{}, nil
	}
	if err != nil {
		return config.Plugins{}, fmt.Errorf("configuration backend: %w", err)
	}
	return config.PluginSettings(doc.Raw)
}

// samePlugins reports whether two plugins: settings disable the same
// plugins and set the same orders. A missing list or map equals an empty
// one; the order of the disabled list does not matter.
func samePlugins(a, b config.Plugins) bool {
	return slices.Equal(slices.Sorted(slices.Values(a.Disabled)), slices.Sorted(slices.Values(b.Disabled))) &&
		maps.EqualFunc(a.Order, b.Order, slices.Equal[[]string])
}

// voterDescribeTimeout bounds the describe calls made once at startup: a
// voter that never answers is left out instead of blocking startup.
const voterDescribeTimeout = 5 * time.Second

// shadowVoters returns the loaded non-internal kernel.decision.voter
// contributions as shadow voters, asked through the voter host adapter.
// They never join the live voter list (router.SetPluginVoters). A voter
// whose describe failed is left out; one asks only the questions its
// describe listed.
func shadowVoters(ctx context.Context, loaded *loader.Loaded) []router.PluginVoter {
	kernel, ok := loaded.Client(slots.Kernel)
	if !ok {
		return nil
	}
	describe, cancel := context.WithTimeout(ctx, voterDescribeTimeout)
	defer cancel()
	var out []router.PluginVoter
	for _, v := range host.ListVoters(describe, kernel, loaded.Registry) {
		if v.Tier == slots.Internal || v.Err != nil {
			continue
		}
		p := router.PluginVoter{ID: v.Plugin}
		if slices.Contains(v.Questions, voterv1.QuestionConfirmRule) {
			p.ConfirmRule = func(ctx context.Context, rule config.Rule, prompt string, private bool) (bool, float64, error) {
				r, err := host.CallVoter(ctx, kernel, v, host.VoterQuestion{Rule: &rule, LatestHuman: prompt, Private: private})
				return r.Local, r.Confidence, err
			}
		}
		if slices.Contains(v.Questions, voterv1.QuestionScoreWorkTypes) {
			p.ScoreWorkTypes = func(ctx context.Context, types []config.WorkType, prompt string, localOnly bool) (config.WorkScores, error) {
				r, err := host.CallVoter(ctx, kernel, v, host.VoterQuestion{WorkTypes: types, Prompt: prompt, LocalOnly: localOnly})
				return r.Scores, err
			}
		}
		if p.ConfirmRule != nil || p.ScoreWorkTypes != nil {
			out = append(out, p)
		}
	}
	return out
}
