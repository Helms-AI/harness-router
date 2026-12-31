package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/harness-router/internal/spi"
)

func holding(g Grant, id string) held { return held{write{g.Scope, id}, g.ReservationID} }

func TestCompetingClaimsAndTerminalEvidence(t *testing.T) {
	dir, a := t.TempDir(), sample()
	p, q := open(t, dir, a), open(t, dir, a)
	g := a.grants["run-1"]
	reserve(t, p, g, "")
	transfer := encode(t, releaseInput{holding(g, "release"), g.Release.Transfer})
	g.SafeBoundary = false
	a.grants["run-1"] = g
	call(t, p, "release", transfer, conflict)
	g.SafeBoundary = true
	a.grants["run-1"] = g
	call(t, p, "release", transfer, "")
	effect := effectInput{holding(g, "apply"), g.Initial, g.ActionRef, g.EffectID}
	call(t, q, "effect", encode(t, effect), conflict)
	done := make(chan *spi.WireError, 2)
	for id, c := range map[string]*Provider{"one": p, "two": q} {
		request := encode(t, claimInput{holding(g, id), g.Release})
		go func() { _, e := c.Call(context.Background(), "claim", request); done <- e }()
	}
	wins := 0
	for range 2 {
		if e := <-done; e == nil {
			wins++
		} else if e.Code != conflict {
			t.Fatal(e)
		}
	}
	if wins != 1 {
		t.Fatalf("claim winners %d", wins)
	}
	call(t, q, "effect", encode(t, effect), conflict)
	effect.Owner = a.proof.Owner
	call(t, p, "effect", encode(t, effect), "")
	commit := encode(t, commitInput{holding(g, "commit"), effect.Owner, "terminal-1"})
	a.proof.ChargeMicros = 701
	call(t, p, "commit", commit, conflict)
	a.proof.ChargeMicros = 500
	call(t, p, "commit", commit, "")
	p.Close()
	q.Close()
	p = open(t, dir, a)
	call(t, p, "effect", encode(t, effect), conflict)
	call(t, p, "commit", commit, conflict)
	body := encode(t, receiptInput{g.Scope, effect.Owner})
	want := encode(t, receiptResult{a.proof})
	for range 2 {
		if got := call(t, p, "receipt", body, ""); string(got) != string(want) {
			t.Fatalf("receipt %s", got)
		}
	}
	a.proof.MessageSHA256 = strings.Repeat("b", 64)
	call(t, p, "receipt", body, spi.ErrPermissionDenied)
	a.revoked = true
	call(t, p, "reconcile", encode(t, write{g.Scope, "apply"}), spi.ErrPermissionDenied)
	if a.calls.Load() != 1 {
		t.Fatal("repeated effect")
	}
}

func TestLostAcknowledgmentCannotResetLiability(t *testing.T) {
	dir, a := t.TempDir(), sample()
	p := open(t, dir, a)
	g := a.grants["run-1"]
	reserve(t, p, g, "")
	a.lost = true
	effect := effectInput{holding(g, "apply"), g.Initial, g.ActionRef, g.EffectID}
	call(t, p, "effect", encode(t, effect), spi.ErrUnavailable)
	p.Close()
	p = open(t, dir, a)
	call(t, p, "effect", encode(t, effect), conflict)
	effect.RequestID = "another"
	call(t, p, "effect", encode(t, effect), conflict)
	call(t, p, "release", encode(t, releaseInput{holding(g, "release"), g.Release.Transfer}), conflict)
	reserve(t, p, a.grants["run-2"], conflict)
	for range 2 {
		got := call(t, p, "reconcile", encode(t, write{g.Scope, "apply"}), "")
		var state reconcileResult
		if json.Unmarshal(got, &state) != nil || state.State != "pending" || state.Reserved != 700 || a.calls.Load() != 1 {
			t.Fatalf("unexpected state %s", got)
		}
	}
}

func TestReservedActionCannotBeSubstituted(t *testing.T) {
	a := sample()
	p := open(t, t.TempDir(), a)
	g := a.grants["run-1"]
	reserve(t, p, g, "")
	g.EffectID = "new-effect"
	a.grants["run-1"] = g
	call(t, p, "effect", encode(t, effectInput{holding(g, "apply"), g.Initial, g.ActionRef, g.EffectID}), spi.ErrPermissionDenied)
	if a.calls.Load() != 0 {
		t.Fatal("entered sink")
	}
}

func TestInvalidEnvelopeAndMissingStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "authority")
	a := sample()
	if _, err := Open(path, "sample-execution", a); err == nil {
		t.Fatal("created missing store")
	}
	p := open(t, dir, a)
	if err := Initialize(path); !os.IsExist(err) {
		t.Fatal("reinitialized store")
	}
	if _, err := Open(path, "sample-execution", nil); err == nil {
		t.Fatal("enabled without authority")
	}
	g := a.grants["run-1"]
	raw := string(encode(t, capacityInput{g.Scope, "source"}))
	for _, b := range []string{
		strings.Replace(raw, "bindingId", "BindingId", 1),
		strings.Replace(raw, "{", "{\"scope\":{},", 1),
		strings.Replace(raw, "generation", "other", 1),
		strings.Replace(raw, "issuerId", "issuerId\":\"other\",\"issuerId", 1),
		raw + "{}",
	} {
		call(t, p, "capacity", json.RawMessage(b), spi.ErrInvalidParams)
	}
}

func TestInjectedSingleton(t *testing.T) {
	a := sample()
	p := open(t, t.TempDir(), a)
	c := spi.NewContainer(spi.WithEnvLookup(func(string) (string, bool) { return "", false }), spi.WithWorkspaceRoot(t.TempDir()), spi.WithInjectedProvider(Contract, p))
	g := a.grants["run-1"]
	request := capacityInput{g.Scope, g.Initial.BindingID}
	opts := spi.SingletonOptions[capacityInput, capacityResult]{FailMode: spi.FailClosed, RequiredFeatures: []string{"capacity", "reserve", "release", "claim", "effect", "commit", "receipt", "reconcile"}}
	out := spi.InvokeSingleton(context.Background(), c, Contract, "capacity", request, opts)
	if !out.OK || out.Transport != spi.TransportInjected || out.Result.Ceiling != g.CeilingMicros || out.ProviderID != g.Scope.ProviderID || out.ContractVersion != "0.1.0" {
		t.Fatalf("wrong injection: %+v", out)
	}
	a.revoked = true
	out = spi.InvokeSingleton(context.Background(), c, Contract, "capacity", request, opts)
	if out.OK || out.FallbackUsed || out.Error == nil || out.Error.Code != spi.ErrPermissionDenied {
		t.Fatalf("did not fail closed: %+v", out)
	}
}

func TestInjectedCapabilityOnly(t *testing.T) {
	raw, err := os.ReadFile("../../capabilities.json")
	if err != nil {
		t.Fatal(err)
	}
	var caps struct {
		Provides []struct {
			Contract, ContractVersion string
			Features, Transports      []string
		}
	}
	if err = json.Unmarshal(raw, &caps); err != nil {
		t.Fatal(err)
	}
	for _, d := range caps.Provides {
		if d.Contract != Contract {
			continue
		}
		p := open(t, t.TempDir(), sample())
		if d.ContractVersion != p.ContractVersion() || strings.Join(d.Features, " ") != strings.Join(p.Features(), " ") || strings.Join(d.Transports, " ") != "injected" {
			t.Fatal("capability drift")
		}
		return
	}
	t.Fatal("missing injected execution capability")
}

// A change of grant, account, run or reservation cannot create a second
// execution lane for an already fenced assignment attempt.
func TestAttemptFenceSurvivesRunAndAccountReplacement(t *testing.T) {
	for _, crossAccount := range []bool{false, true} {
		a, dir := sample(), t.TempDir()
		first, other := a.grants["run-1"], a.grants["run-2"]
		first.CeilingMicros = 2000
		other.CeilingMicros = 2000
		other.Scope.AssignmentID = first.Scope.AssignmentID
		other.Scope.GrantRef = "replacement-grant"
		other.Scope.CheckpointID = "replacement-checkpoint"
		other.Scope.Generation++
		other.Scope.BudgetID = "other-limit"
		other.Initial.OwnerID = "third"
		other.ActionRef = "another-action"
		other.EffectID = "another-effect"
		if crossAccount {
			other.Scope.AccountID = "other-account"
		}
		a.grants[first.Scope.RunID] = first
		a.grants[other.Scope.RunID] = other
		p := open(t, dir, a)
		reserve(t, p, first, "")
		call(t, p, "release", encode(t, releaseInput{holding(first, "release"), first.Release.Transfer}), "")
		reserve(t, p, other, conflict)
		call(t, p, "claim", encode(t, claimInput{holding(first, "claim"), first.Release}), "")
		call(t, p, "effect", encode(t, effectInput{holding(first, "apply"), a.proof.Owner, first.ActionRef, first.EffectID}), "")
		call(t, p, "commit", encode(t, commitInput{holding(first, "commit"), a.proof.Owner, "terminal-1"}), "")
		p.Close()
		p = open(t, dir, a)
		reserve(t, p, other, conflict)
		call(t, p, "effect", encode(t, effectInput{holding(other, "apply"), other.Initial, other.ActionRef, other.EffectID}), conflict)
		if a.calls.Load() != 1 {
			t.Fatal("second sink invocation")
		}
		other.Scope.Attempt++
		a.grants[other.Scope.RunID] = other
		reserve(t, p, other, "")
	}
}
