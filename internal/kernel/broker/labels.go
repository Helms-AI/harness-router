package broker

import (
	"errors"

	"github.com/ryanhelms/harness-router/internal/kernel/slots"
	"github.com/ryanhelms/harness-router/sdk/go/labels"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// These alias the registry's types, so the loader's Plugin and
// Contribution records carry them unchanged.
type (
	Grant    = slots.Grant
	Label    = slots.Label
	Locality = slots.Locality
)

const (
	Network       = slots.Network
	LocalVerified = slots.LocalVerified
)

// Data labels a call can carry.
const (
	Prompt        Label = "prompt"         // the turn's prompt text
	Private       Label = "private"        // a private turn
	WorkspacePath Label = "workspace-path" // a path in the user's workspace
)

// Grants that cover labels.
const (
	PromptRead    Grant = "prompt.read"
	PromptPrivate Grant = "prompt.private"
	WorkspaceRead Grant = "workspace.read"
)

var (
	ErrLabelDenied   = errors.New("broker: label not granted")
	ErrDepth         = errors.New("broker: nesting depth exceeded")
	ErrReplyInvalid  = errors.New("broker: reply rejected by the slot's validator")
	ErrCaller        = errors.New("broker: caller may not call this slot")
	ErrNotHandler    = errors.New("broker: slot contribution is not a broker.Handler")
	ErrPanic         = errors.New("broker: handler panicked")
	ErrNoContributor = errors.New("broker: plugin does not contribute to this slot")
)

// wrongTable, when set, answers in place of the shared table, whatever the
// grants. It is nil outside tests: a test sets it to a wrong table to see
// the hard-coded private gate hold. It takes no grants so the grant buffer
// in holds stays on the stack.
var wrongTable func(wire.Tier, wire.Locality, wire.Label) bool

// holds reports whether a plugin of this tier, with these grants and
// locality, may receive or pass data with label l. The kernel holds every
// label; that exception is not in the table. Every other answer comes from
// the shared table, but the private gate is also written here, so one bad
// edit to labels.json cannot open it: the third-party tier never holds
// private, whatever its grants and locality, and private data reaches only
// local-verified code.
func holds(plugin string, tier slots.Tier, grants []Grant, loc Locality, l Label) bool {
	if plugin == slots.Kernel {
		return true
	}
	if l == Private && ((tier != slots.Internal && tier != slots.Private) || loc != LocalVerified) {
		return false
	}
	if wrongTable != nil {
		return wrongTable(wireTier(tier), wireLocality(loc), wire.Label(l))
	}
	// Plugins carry a few grants; the buffer keeps the conversion off the
	// heap on the hot path.
	var buf [8]wire.Grant
	gs := buf[:0]
	for _, g := range grants {
		gs = append(gs, wire.Grant(g))
	}
	return labels.Holds(wireTier(tier), gs, wireLocality(loc), wire.Label(l))
}

// wireTier names tier as the table does. An unknown tier gets no name, so
// the table refuses it.
func wireTier(tier slots.Tier) wire.Tier {
	switch tier {
	case slots.Internal:
		return wire.TierInternal
	case slots.Private:
		return wire.TierPrivate
	case slots.ThirdParty:
		return wire.TierThirdParty
	}
	return ""
}

// wireLocality names loc as the table does. An unknown locality gets no
// name, so it is not local-verified.
func wireLocality(loc Locality) wire.Locality {
	switch loc {
	case Network:
		return wire.LocalityNetwork
	case LocalVerified:
		return wire.LocalityLocalVerified
	}
	return ""
}

// holdsAll returns the first label in ls the plugin does not hold.
func holdsAll(plugin string, tier slots.Tier, grants []Grant, loc Locality, ls []Label) (Label, bool) {
	for _, l := range ls {
		if !holds(plugin, tier, grants, loc, l) {
			return l, false
		}
	}
	return "", true
}
