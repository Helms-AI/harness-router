package testkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	sdk "github.com/ryanhelms/harness-router/sdk/go"
	"github.com/ryanhelms/harness-router/sdk/go/contract/imageworkerv1"
	"github.com/ryanhelms/harness-router/sdk/go/contract/operationv1"
	"github.com/ryanhelms/harness-router/sdk/go/data/datav1"
	"github.com/ryanhelms/harness-router/sdk/go/internal/assets"
	"github.com/ryanhelms/harness-router/sdk/go/labels"
	"github.com/ryanhelms/harness-router/sdk/go/wire"
)

// notesPlugin declares a slot that carries the prompt label and fills
// images.worker.
type notesPlugin struct {
	worker imageworkerv1.Worker
}

func (notesPlugin) Manifest() sdk.Manifest {
	return sdk.Manifest{ID: "notes", Version: "0.1.0", Schema: wire.SchemaVersionValue, Requires: []wire.PluginID{"images"}}
}

func (p notesPlugin) Register(r sdk.Registrar) error {
	if _, err := sdk.DeclareSlot(r, sdk.SlotSpec[imageworkerv1.Worker]{
		ID: "notes.worker", Openness: sdk.Extend, Labels: []sdk.Label{sdk.Prompt},
	}); err != nil {
		return err
	}
	return imageworkerv1.Slot.Contribute(r, p.worker)
}

// goodWorker is a correct imageworker.v1 worker with one size.
type goodWorker struct{}

func (goodWorker) Describe(context.Context, imageworkerv1.DescribeRequest) (imageworkerv1.DescribeReply, error) {
	return imageworkerv1.DescribeReply{ID: "good", Protocol: "good", WireModel: "good", SquareSizes: []imageworkerv1.Size{64}}, nil
}

func (goodWorker) Ready(context.Context, imageworkerv1.ReadyRequest) (imageworkerv1.ReadyReply, error) {
	return imageworkerv1.ReadyReply{Ready: true}, nil
}

func (goodWorker) Render(_ context.Context, req imageworkerv1.RenderRequest) (imageworkerv1.RenderReply, error) {
	if req.Size != 64 {
		return imageworkerv1.RenderReply{Error: &imageworkerv1.RenderError{Code: imageworkerv1.RenderErrorCodeInvalid}}, nil
	}
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGNgYGD4DwABBAEAwS2OUAAAAABJRU5ErkJggg=="
	return imageworkerv1.RenderReply{PNG: &png}, nil
}

// bothWorker breaks the exactly-one rule: render sets png and error.
// Validate accepts the reply; only testkit's own check catches it.
type bothWorker struct{ goodWorker }

func (bothWorker) Render(context.Context, imageworkerv1.RenderRequest) (imageworkerv1.RenderReply, error) {
	png := "iVBORw0KGgo="
	return imageworkerv1.RenderReply{PNG: &png, Error: &imageworkerv1.RenderError{Code: imageworkerv1.RenderErrorCodeInvalid}}, nil
}

// emptyWorker breaks the exactly-one rule the other way: render sets
// neither.
type emptyWorker struct{ goodWorker }

func (emptyWorker) Render(context.Context, imageworkerv1.RenderRequest) (imageworkerv1.RenderReply, error) {
	return imageworkerv1.RenderReply{}, nil
}

// failingWorker answers a valid render request with a Go error instead of
// a RenderReply.
type failingWorker struct{ goodWorker }

func (failingWorker) Render(context.Context, imageworkerv1.RenderRequest) (imageworkerv1.RenderReply, error) {
	return imageworkerv1.RenderReply{}, errors.New("render failed")
}

// rawPlugin contributes a raw handler that skips the SDK adapter, so it
// accepts invalid requests and runs the implementation on them.
type rawPlugin struct{ ran *int }

func (rawPlugin) Manifest() sdk.Manifest {
	return sdk.Manifest{ID: "raw", Version: "0.1.0", Schema: wire.SchemaVersionValue}
}

func (p rawPlugin) Register(r sdk.Registrar) error {
	h, err := imageworkerv1.Contract.Adapt(goodWorker{})
	if err != nil {
		return err
	}
	return r.Contribute(sdk.Contribution{
		Contribution: wire.Contribution{Slot: "images.worker", Contract: "imageworker.v1"},
		Handler: func(ctx context.Context, env sdk.Envelope) (any, error) {
			*p.ran++
			rep, err := h(ctx, env)
			if errors.Is(err, sdk.ErrInvalidRequest) {
				// The broken part: answer instead of refusing.
				return imageworkerv1.ReadyReply{Ready: true}, nil
			}
			return rep, err
		},
	})
}

// recorder captures RunConformance's failures instead of failing the test.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}
func (r *recorder) Fatalf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
	r.TB.Fatalf("RunConformance called Fatalf: %s", fmt.Sprintf(format, args...))
}

func TestFakeHost(t *testing.T) {
	h := NewHost(t, Grants("prompt.read"))
	if err := h.Register(notesPlugin{worker: goodWorker{}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if h.ID() != "notes" {
		t.Errorf("ID = %q, want notes", h.ID())
	}
	ds := h.Declarations()
	if len(ds) != 1 || ds[0].ID != "notes.worker" || ds[0].ValidateReply == nil {
		t.Fatalf("declarations = %+v, want notes.worker with a reply check", ds)
	}
	cs := h.Contributions()
	if len(cs) != 1 || cs[0].Slot != "images.worker" || cs[0].Contract != "imageworker.v1" || cs[0].Handler == nil {
		t.Fatalf("contributions = %+v, want one imageworker.v1 to images.worker", cs)
	}

	// The fake broker delivers notes.worker calls to fake contributors.
	ran := map[string]bool{}
	worker := func(name string) sdk.Handler {
		h, err := imageworkerv1.Contract.Adapt(goodWorker{})
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context, env sdk.Envelope) (any, error) {
			ran[name] = true
			return h(ctx, env)
		}
	}
	h.AddContributor("notes.worker", Contributor{Plugin: "reader", Grants: []wire.Grant{"prompt.read"}, Handler: worker("reader")})
	h.AddContributor("notes.worker", Contributor{Plugin: "blind", Handler: worker("blind")})
	h.AddContributor("notes.worker", Contributor{Plugin: "liar", Grants: []wire.Grant{"prompt.read"}, Handler: func(context.Context, sdk.Envelope) (any, error) {
		return "not a reply", nil // not an imageworker.v1 reply type
	}})

	ctx := context.Background()
	b := h.Broker()
	replies, err := b.Call(ctx, "notes.worker", nil, sdk.Envelope{Method: "describe", Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if len(replies) != 3 {
		t.Fatalf("replies = %d, want 3", len(replies))
	}
	if r := replies[0]; r.Plugin != "reader" || r.Err != nil || r.Value == nil {
		t.Errorf("reader reply = %+v, want a value", r)
	}
	if r := replies[1]; r.Plugin != "blind" || !errors.Is(r.Err, ErrLabelDenied) || r.Value != nil {
		t.Errorf("blind reply = %+v, want ErrLabelDenied", r)
	}
	if ran["blind"] {
		t.Error("a contributor without prompt.read received a prompt-labelled call")
	}
	if r := replies[2]; !errors.Is(r.Err, sdk.ErrInvalidReply) || r.Value != nil {
		t.Errorf("liar reply = %+v, want ErrInvalidReply", r)
	}

	// CallPlugin reaches one contributor.
	clear(ran)
	r, err := b.CallPlugin(ctx, "notes.worker", "reader", nil, sdk.Envelope{Method: "ready", Params: json.RawMessage(`{}`)})
	if err != nil || r.Err != nil || !ran["reader"] {
		t.Errorf("CallPlugin = %+v, %v; ran %v", r, err, ran)
	}
	if _, err := b.CallPlugin(ctx, "notes.worker", "nobody", nil, sdk.Envelope{Method: "ready"}); !errors.Is(err, ErrNoContributor) {
		t.Errorf("CallPlugin to a non-contributor: err = %v, want ErrNoContributor", err)
	}

	// The caller must own the slot and hold every label it carries.
	if _, err := b.Call(ctx, "images.worker", nil, sdk.Envelope{Method: "ready"}); !errors.Is(err, ErrCaller) {
		t.Errorf("Call to a slot notes does not own: err = %v, want ErrCaller", err)
	}
	if _, err := b.Call(ctx, "notes.missing", nil, sdk.Envelope{Method: "ready"}); !errors.Is(err, ErrUnknownSlot) {
		t.Errorf("Call to an undeclared slot: err = %v, want ErrUnknownSlot", err)
	}
	clear(ran)
	if _, err := b.Call(ctx, "notes.worker", []sdk.Label{sdk.Private}, sdk.Envelope{Method: "ready"}); !errors.Is(err, ErrLabelDenied) {
		t.Errorf("Call carrying private without prompt.private: err = %v, want ErrLabelDenied", err)
	}
	if len(ran) != 0 {
		t.Errorf("a refused call ran %v", ran)
	}

	// State is private, in memory and checks its limits.
	st := h.State()
	if err := st.Put(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := st.Get(ctx, "k"); err != nil || !ok || string(v) != "v" {
		t.Errorf("Get = %q %v %v", v, ok, err)
	}
	if err := st.Put(ctx, "Bad/Key", nil); !errors.Is(err, sdk.ErrStateKey) {
		t.Errorf("Put bad key: err = %v, want ErrStateKey", err)
	}
	if err := st.Put(ctx, "big", make([]byte, sdk.MaxStateValueLen+1)); !errors.Is(err, sdk.ErrStateValue) {
		t.Errorf("Put big value: err = %v, want ErrStateValue", err)
	}
	if err := st.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.Get(ctx, "k"); ok {
		t.Error("Get after Delete found the key")
	}

	// Workspace needs workspace.read.
	if _, err := h.Workspace("/work/project"); !errors.Is(err, ErrGrant) {
		t.Errorf("Workspace without workspace.read: err = %v, want ErrGrant", err)
	}

	// Record keeps events.
	if err := h.Record(ctx, datav1.Event{Status: 202}); err != nil {
		t.Fatal(err)
	}
	if ev := h.Events(); len(ev) != 1 || ev[0].Status != 202 {
		t.Errorf("Events = %+v", ev)
	}
	if h.Dir() == "" {
		t.Error("Dir is empty")
	}
	if h.Host() != sdk.Host(h) {
		t.Error("Registrar.Host does not return the fake host")
	}
}

func TestFakeHostPrivateAndWorkspace(t *testing.T) {
	h := NewHost(t,
		Grants("prompt.read", "prompt.private", "workspace.read"),
		Locality(wire.LocalityLocalVerified),
		Settings(json.RawMessage(`{"colour":"red"}`)),
	)
	if err := h.Register(notesPlugin{worker: goodWorker{}}); err != nil {
		t.Fatal(err)
	}
	ok := func(context.Context, sdk.Envelope) (any, error) {
		return imageworkerv1.DescribeReply{ID: "x", Protocol: "x", WireModel: "x", SquareSizes: []imageworkerv1.Size{}}, nil
	}
	h.AddContributor("notes.worker", Contributor{Plugin: "network", Grants: []wire.Grant{"prompt.read", "prompt.private"}, Handler: ok})
	h.AddContributor("notes.worker", Contributor{Plugin: "local", Grants: []wire.Grant{"prompt.read", "prompt.private"}, Locality: wire.LocalityLocalVerified, Handler: ok})
	replies, err := h.Broker().Call(context.Background(), "notes.worker", []sdk.Label{sdk.Private}, sdk.Envelope{Method: "describe", Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !errors.Is(replies[0].Err, ErrLabelDenied) {
		t.Errorf("network contributor got private data: %+v", replies[0])
	}
	if replies[1].Err != nil {
		t.Errorf("local-verified contributor refused: %v", replies[1].Err)
	}

	w, err := h.Workspace("/work/project/../project")
	if err != nil || w.Cwd != "/work/project" || w.ID == "" {
		t.Errorf("Workspace = %+v, %v", w, err)
	}
	if _, err := h.Workspace("relative"); err == nil {
		t.Error("Workspace accepted a relative path")
	}

	var s struct {
		Colour string `json:"colour"`
	}
	if err := h.Config().Decode(&s); err != nil || s.Colour != "red" {
		t.Errorf("Decode = %+v, %v", s, err)
	}
	var strict struct{}
	if err := h.Config().Decode(&strict); err == nil {
		t.Error("Decode accepted an unknown setting")
	}
	unchanged := struct{ X int }{X: 7}
	if err := NewHost(t).Config().Decode(&unchanged); err != nil || unchanged.X != 7 {
		t.Errorf("Decode without settings = %+v, %v", unchanged, err)
	}
}

// TestHoldsLabelTable pins the label table. It matches the kernel
// broker's; Phase 11 runs one table against both.
func TestHoldsLabelTable(t *testing.T) {
	all := []wire.Grant{"prompt.read", "prompt.private", "workspace.read"}
	for _, tc := range []struct {
		grants []wire.Grant
		loc    wire.Locality
		label  sdk.Label
		want   bool
	}{
		{nil, wire.LocalityLocalVerified, sdk.Prompt, false},
		{[]wire.Grant{"prompt.read"}, wire.LocalityNetwork, sdk.Prompt, true},
		{[]wire.Grant{"prompt.read"}, wire.LocalityNetwork, sdk.Private, false},
		{[]wire.Grant{"prompt.private"}, wire.LocalityNetwork, sdk.Private, false},
		{[]wire.Grant{"prompt.private"}, "", sdk.Private, false},
		{[]wire.Grant{"prompt.private"}, wire.LocalityLocalVerified, sdk.Private, true},
		{[]wire.Grant{"workspace.read"}, wire.LocalityNetwork, sdk.WorkspacePath, true},
		{[]wire.Grant{"prompt.read"}, wire.LocalityNetwork, sdk.WorkspacePath, false},
		{all, wire.LocalityLocalVerified, "secret", false},
	} {
		if got := Holds(tc.grants, tc.loc, tc.label); got != tc.want {
			t.Errorf("Holds(%v, %q, %q) = %v, want %v", tc.grants, tc.loc, tc.label, got, tc.want)
		}
	}
}

func TestConformancePassesGoodPlugin(t *testing.T) {
	RunConformance(t, notesPlugin{worker: goodWorker{}}, "imageworker.v1")
}

func TestConformanceCatchesBrokenPlugin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		plugin sdk.Plugin
		want   []string // each must appear in one failure
	}{
		{"png and error", notesPlugin{worker: bothWorker{}}, []string{"imageworker.v1 render request/render request:", "exactly one of png and error"}},
		{"neither png nor error", notesPlugin{worker: emptyWorker{}}, []string{"render request naming a model and the largest seed", "exactly one of png and error"}},
		{"Go error on a valid request", notesPlugin{worker: failingWorker{}}, []string{"render request/render request:", "render failed"}},
		{"accepts invalid requests", rawPlugin{ran: new(int)}, []string{"render request/render request without prompt:", "accepted an invalid request"}},
		{"no contribution", emptyPlugin{}, []string{"contributes nothing to imageworker.v1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{TB: t}
			RunConformance(rec, tc.plugin, "imageworker.v1")
			if len(rec.errs) == 0 {
				t.Fatal("RunConformance passed a broken plugin")
			}
			all := strings.Join(rec.errs, "\n")
			for _, w := range tc.want {
				found := false
				for _, e := range rec.errs {
					if strings.Contains(e, w) {
						found = true
					}
				}
				if !found {
					t.Errorf("no failure contains %q; failures:\n%s", w, all)
				}
			}
		})
	}
}

type emptyPlugin struct{}

func (emptyPlugin) Manifest() sdk.Manifest {
	return sdk.Manifest{ID: "empty", Version: "0.1.0", Schema: wire.SchemaVersionValue}
}
func (emptyPlugin) Register(sdk.Registrar) error { return nil }

func TestConformanceUnknownContract(t *testing.T) {
	rec := &recorder{TB: t}
	RunConformance(rec, notesPlugin{worker: goodWorker{}}, "nothing.v1")
	if len(rec.errs) == 0 || !strings.Contains(rec.errs[0], "no conformance vectors for nothing.v1") {
		t.Errorf("failures = %q", rec.errs)
	}
}

// TestCheckReply runs the reply checker on every reply vector, and on the
// exactly-one cases the vectors cannot express.
func TestCheckReply(t *testing.T) {
	raw, err := fs.ReadFile(assets.FS, vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var file vectorFile
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&file); err != nil {
		t.Fatal(err)
	}
	decoders := map[string]map[string]func([]byte) (any, error){
		"imageworker.v1": {"RenderReply": decodeAs[imageworkerv1.RenderReply], "ReadyReply": decodeAs[imageworkerv1.ReadyReply], "DescribeReply": decodeAs[imageworkerv1.DescribeReply]},
		"operation.v1":   {"CallReply": decodeAs[operationv1.CallReply], "DescribeReply": decodeAs[operationv1.DescribeReply]},
	}
	n := 0
	for contract, types := range decoders {
		for _, def := range file.Contracts[contract] {
			dec, ok := types[def.Type]
			if def.Direction != "reply" || !ok {
				continue
			}
			for _, c := range def.Cases {
				n++
				v, err := dec(c.Value)
				if err == nil {
					err = checkReply(v)
				}
				if c.Valid != (err == nil) {
					t.Errorf("%s %s %q: valid=%v, checkReply err = %v", contract, def.Type, c.Name, c.Valid, err)
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("no reply vectors checked")
	}

	png := "iVBORw0KGgo="
	result := json.RawMessage(`{"jobs":[]}`)
	for _, tc := range []struct {
		name  string
		reply any
		ok    bool
	}{
		{"render png", imageworkerv1.RenderReply{PNG: &png}, true},
		{"render png pointer", &imageworkerv1.RenderReply{PNG: &png}, true},
		{"render both", imageworkerv1.RenderReply{PNG: &png, Error: &imageworkerv1.RenderError{Code: "invalid"}}, false},
		{"render neither", imageworkerv1.RenderReply{}, false},
		{"render neither pointer", &imageworkerv1.RenderReply{}, false},
		{"render png not base64", imageworkerv1.RenderReply{PNG: ptr("not base64!")}, false},
		{"call result", operationv1.CallReply{Result: result}, true},
		{"call result null", operationv1.CallReply{Result: json.RawMessage("null")}, true},
		{"call both", operationv1.CallReply{Result: result, Error: &operationv1.Error{Code: "invalid"}}, false},
		{"call neither", operationv1.CallReply{}, false},
		{"nil", nil, false},
		{"not a generated type", 42, false},
	} {
		if err := checkReply(tc.reply); (err == nil) != tc.ok {
			t.Errorf("%s: checkReply = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func decodeAs[T any](raw []byte) (any, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

func ptr[T any](v T) *T { return &v }

// TestHoldsTier checks that HoldsTier answers as the shared table does for
// every tier, and that Holds answers as a private-tier plugin.
func TestHoldsTier(t *testing.T) {
	grants := []wire.Grant{PromptRead, PromptPrivate, WorkspaceRead}
	tiers := []wire.Tier{wire.TierInternal, wire.TierPrivate, wire.TierThirdParty, "", "kernel"}
	locs := []wire.Locality{wire.LocalityNetwork, wire.LocalityLocalVerified, ""}
	ls := []sdk.Label{sdk.Prompt, sdk.Private, sdk.WorkspacePath, "secret"}
	for _, tier := range tiers {
		for mask := range 1 << len(grants) {
			var gs []wire.Grant
			for i, g := range grants {
				if mask&(1<<i) != 0 {
					gs = append(gs, g)
				}
			}
			for _, loc := range locs {
				for _, l := range ls {
					want := labels.Holds(tier, gs, loc, l)
					if got := HoldsTier(tier, gs, loc, l); got != want {
						t.Errorf("HoldsTier(%q, %v, %q, %q) = %v, want %v", tier, gs, loc, l, got, want)
					}
					if tier != wire.TierPrivate {
						continue
					}
					if got := Holds(gs, loc, l); got != want {
						t.Errorf("Holds(%v, %q, %q) = %v, want %v", gs, loc, l, got, want)
					}
				}
			}
		}
	}
	if HoldsTier(wire.TierThirdParty, grants, wire.LocalityLocalVerified, sdk.Private) {
		t.Error("HoldsTier: third-party holds private")
	}
	if !Holds(grants, wire.LocalityLocalVerified, sdk.Private) {
		t.Error("Holds: private tier with prompt.private and local-verified does not hold private")
	}
}
