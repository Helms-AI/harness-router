package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanhelms/harness-router/internal/spi"
)

type authority struct {
	grants                 map[string]Grant
	proof                  Commitment
	calls                  atomic.Int32
	lost, revoked, invalid bool
}

func (a *authority) Authorize(_ context.Context, s Scope, op string) (Grant, error) {
	g, ok := a.grants[s.RunID]
	if !ok || a.revoked {
		return Grant{}, errors.New("denied")
	}
	return g, nil
}

func (a *authority) Apply(_ context.Context, e Action) error {
	a.calls.Add(1)
	if a.lost || e.MaximumMicros != 700 || e.ActionRef != "approved-1" {
		return errors.New("uncertain")
	}
	return nil
}

func (a *authority) Verify(_ context.Context, e Action, ref string) (Commitment, error) {
	if a.invalid || ref != "terminal-1" || e.Owner != a.proof.Owner {
		return Commitment{}, errors.New("invalid")
	}
	return a.proof, nil
}

func sample() *authority {
	s := Scope{
		GrantRef: "grant-1", Generation: 3, IssuerID: "authority", ProviderID: "sample-execution",
		InstallationID: "install-1", ProjectID: "project-1", AccountID: "account-1", TargetID: "target-1",
		MissionID: "mission-1", AssignmentID: "step-1", CheckpointID: "checkpoint-1", Revision: "revision-1",
		RunID: "run-1", CorrelationID: "job-1", Attempt: 1, ExpiresAt: "2099-01-01T00:00:00Z",
		BudgetID: "shared-limit", Currency: "USD",
	}
	g := Grant{
		Scope: s, Initial: Owner{"first", "source", 1}, AvailableSlots: 1, ReservationID: "hold-1",
		CeilingMicros: 1000, MaximumMicros: 700, Metered: true, SafeBoundary: true,
		ActionRef: "approved-1", EffectID: "effect-1",
	}
	g.Release = Release{Transfer{g.Initial, "second", "destination", "pin-1", "cursor-1"}, "release-1", 1}
	second := g
	second.Scope.RunID = "run-2"
	second.Scope.CorrelationID = "job-2"
	second.Scope.AssignmentID = "step-2"
	second.ReservationID = "hold-2"
	return &authority{grants: map[string]Grant{"run-1": g, "run-2": second}, proof: Commitment{"authority", Owner{"second", "destination", 2}, "receipt-1", strings.Repeat("a", 64), "proof-1", 500}}
}

func open(t *testing.T, dir string, a *authority) *Provider {
	t.Helper()
	if err := Initialize(filepath.Join(dir, "authority")); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	p, err := Open(filepath.Join(dir, "authority"), "sample-execution", a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func call(t *testing.T, p *Provider, op string, v json.RawMessage, want spi.ErrorCode) json.RawMessage {
	t.Helper()
	r, e := p.Call(context.Background(), op, v)
	if (e == nil && want != "") || (e != nil && e.Code != want) {
		t.Fatalf("%s: expected %q got %v", op, want, e)
	}
	if e != nil && (e.Retryable || r != nil) {
		t.Fatal("error must not release data or allow retry")
	}
	return r
}

func encode[T any](t *testing.T, x T) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(x)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func reserve(t *testing.T, p *Provider, g Grant, want spi.ErrorCode) {
	t.Helper()
	call(t, p, "reserve", encode(t, reserveInput{write{g.Scope, "reserve-" + g.Scope.RunID}, g.Initial, g.MaximumMicros}), want)
}

func TestSharedLiabilityAcrossConnections(t *testing.T) {
	a := sample()
	dir := t.TempDir()
	p, q := open(t, dir, a), open(t, dir, a)
	done := make(chan *spi.WireError, 2)
	for i, c := range []*Provider{p, q} {
		g := a.grants[[]string{"run-1", "run-2"}[i]]
		b := encode(t, reserveInput{write{g.Scope, "reserve-" + g.Scope.RunID}, g.Initial, g.MaximumMicros})
		go func() { _, e := c.Call(context.Background(), "reserve", b); done <- e }()
	}
	successes := 0
	for range 2 {
		if e := <-done; e == nil {
			successes++
		} else if e.Code != "CONFLICT" {
			t.Fatal(e)
		}
	}
	if successes != 1 {
		t.Fatalf("%d reservations passed", successes)
	}
}

func TestAuthorityAndDeadline(t *testing.T) {
	for _, change := range []func(*Grant){
		func(g *Grant) { g.Metered = false },
		func(g *Grant) { g.Uncertain = true },
		func(g *Grant) { g.Scope.ExpiresAt = time.Unix(1, 0).UTC().Format(time.RFC3339) },
		func(g *Grant) { g.AvailableSlots = 0 },
	} {
		a := sample()
		g := a.grants["run-1"]
		change(&g)
		a.grants["run-1"] = g
		reserve(t, open(t, t.TempDir(), a), g, spi.ErrPermissionDenied)
	}
}

func TestPublishedConformance(t *testing.T) {
	path := os.Getenv("EXECUTION_TCK")
	if path == "" {
		t.Skip("supply the conformance suite to check its wire examples")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var suite struct {
		Contract string
		Version  string
		Fixtures []struct {
			Op     string
			Result json.RawMessage
		}
		Checks []struct {
			ID, Op          string
			Params          json.RawMessage
			ExpectOK        bool
			ExpectErrorCode spi.ErrorCode
			Repeat          int
			Assertions      []struct {
				Path   string
				Equals json.RawMessage
			}
		}
	}
	if json.Unmarshal(b, &suite) != nil || suite.Contract != Contract || suite.Version != "0.1.0" || len(suite.Checks) != 36 {
		t.Fatal("wrong suite")
	}
	a := sample()
	p := open(t, t.TempDir(), a)
	fixtures := map[string]json.RawMessage{}
	for _, f := range suite.Fixtures {
		fixtures[f.Op] = f.Result
	}
	for _, c := range suite.Checks {
		t.Log(c.ID)
		if c.ExpectOK != (c.ExpectErrorCode == "") {
			t.Fatal("invalid expectation")
		}
		for range max(1, c.Repeat) {
			result := call(t, p, c.Op, c.Params, c.ExpectErrorCode)
			if c.ExpectOK && !exact(result, fixtures[c.Op]) {
				t.Fatal("unexpected result fields")
			}
			for _, check := range c.Assertions {
				field := result
				for _, name := range strings.Split(strings.TrimPrefix(check.Path, "$."), ".") {
					var obj map[string]json.RawMessage
					if json.Unmarshal(field, &obj) != nil {
						t.Fatal("missing object")
					}
					field = obj[name]
				}
				if string(field) != string(check.Equals) {
					t.Fatalf("%s: %s != %s", check.Path, field, check.Equals)
				}
			}
		}
	}
	if a.calls.Load() != 1 {
		t.Fatal("unexpected effect count")
	}
}
