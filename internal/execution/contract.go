// Package execution implements the optional injected execution-provider transport.
package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/ryanhelms/harness-router/internal/spi"
)

const Contract = "execution-provider@0.1"
const maxInteger = 1<<53 - 1
const conflict spi.ErrorCode = "CONFLICT"

type Scope struct {
	GrantRef       string `json:"grantRef"`
	Generation     int64  `json:"generation"`
	IssuerID       string `json:"issuerId"`
	ProviderID     string `json:"providerId"`
	InstallationID string `json:"installationId"`
	ProjectID      string `json:"projectId"`
	AccountID      string `json:"accountId"`
	TargetID       string `json:"targetId"`
	MissionID      string `json:"missionId"`
	AssignmentID   string `json:"assignmentId"`
	CheckpointID   string `json:"checkpointId"`
	Revision       string `json:"revision"`
	RunID          string `json:"runId"`
	CorrelationID  string `json:"correlationId"`
	Attempt        int64  `json:"attempt"`
	ExpiresAt      string `json:"expiresAt"`
	BudgetID       string `json:"budgetId"`
	Currency       string `json:"currency"`
}

type Owner struct {
	OwnerID   string `json:"ownerId"`
	BindingID string `json:"bindingId"`
	Fence     int64  `json:"fence"`
}

type Transfer struct {
	Previous      Owner  `json:"previous"`
	DestinationID string `json:"destinationId"`
	BindingID     string `json:"bindingId"`
	PinRef        string `json:"pinRef"`
	CursorRef     string `json:"cursorRef"`
}

type Release struct {
	Transfer
	ReleaseID         string `json:"releaseId"`
	ReleaseGeneration int64  `json:"releaseGeneration"`
}

type Commitment struct {
	IssuerID      string `json:"issuerId"`
	Owner         Owner  `json:"owner"`
	ReceiptRef    string `json:"receiptRef"`
	MessageSHA256 string `json:"messageSha256"`
	SignatureRef  string `json:"signatureRef"`
	ChargeMicros  int64  `json:"chargeMicros"`
}

type Grant struct {
	Scope                                        Scope
	Initial                                      Owner
	Release                                      Release
	ReservationID, ActionRef, EffectID           string
	AvailableSlots, CeilingMicros, MaximumMicros int64
	Metered, SafeBoundary, Uncertain             bool
}

type Action struct {
	Scope                                         Scope
	Owner                                         Owner
	ReservationID, RequestID, EffectID, ActionRef string
	MaximumMicros                                 int64
}

// Authority is injected by the protected host. Authorize resolves the caller's
// current grant independently for this operation. SafeBoundary attests that
// the previous sink is quiescent and no result exists. Apply MUST enforce
// the live fence, action identity and maximum at its own sink atomically.
// Verify authenticates a final charge and signature for the entire action.
type Authority interface {
	Authorize(context.Context, Scope, string) (Grant, error)
	Apply(context.Context, Action) error
	Verify(context.Context, Action, string) (Commitment, error)
}

type capacityInput struct {
	Scope     Scope  `json:"scope"`
	BindingID string `json:"bindingId"`
}

type write struct {
	Scope     Scope  `json:"scope"`
	RequestID string `json:"requestId"`
}

type reserveInput struct {
	write
	Owner         Owner `json:"owner"`
	MaximumMicros int64 `json:"maximumMicros"`
}

type held struct {
	write
	ReservationID string `json:"reservationId"`
}

type releaseInput struct {
	held
	Transfer
}

type claimInput struct {
	held
	Release Release `json:"release"`
}

type effectInput struct {
	held
	Owner     Owner  `json:"owner"`
	ActionRef string `json:"actionRef"`
	EffectID  string `json:"effectId"`
}

type commitInput struct {
	held
	Owner       Owner  `json:"owner"`
	EvidenceRef string `json:"evidenceRef"`
}

type receiptInput struct {
	Scope Scope `json:"scope"`
	Owner Owner `json:"owner"`
}

var ref = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$")
var currency = regexp.MustCompile("^[A-Z]{3}$")
var digest = regexp.MustCompile("^[a-f0-9]{64}$")

func refs(values ...string) bool {
	for _, v := range values {
		if !ref.MatchString(v) {
			return false
		}
	}
	return true
}

func positive(v int64) bool { return v > 0 && v <= maxInteger }

func (o Owner) valid() bool { return refs(o.OwnerID, o.BindingID) && positive(o.Fence) }

func (m Transfer) valid() bool {
	return m.Previous.valid() && refs(m.DestinationID, m.BindingID, m.PinRef, m.CursorRef)
}

func (s Scope) valid() bool {
	_, err := time.Parse(time.RFC3339Nano, s.ExpiresAt)
	return err == nil && len(s.ExpiresAt) <= 40 && currency.MatchString(s.Currency) && positive(s.Generation) && positive(s.Attempt) &&
		refs(s.GrantRef, s.IssuerID, s.ProviderID, s.InstallationID, s.ProjectID, s.AccountID, s.TargetID, s.MissionID, s.AssignmentID, s.CheckpointID, s.Revision, s.RunID, s.CorrelationID, s.BudgetID)
}

// Exact shape rejects duplicate, missing and case-aliased keys, including
// nested keys that encoding/json would otherwise silently coalesce.
func exact(raw, expected []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(expected, &fields) != nil || fields == nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return false
		}
		k, ok := key.(string)
		if !ok {
			return false
		}
		e, found := fields[k]
		var v json.RawMessage
		if !found || d.Decode(&v) != nil || bytes.Equal(v, []byte("null")) {
			return false
		}
		if e[0] == '{' && !exact(v, e) {
			return false
		}
		delete(fields, k)
	}
	return len(fields) == 0
}

func parse[T any](raw []byte, v *T) bool {
	if json.Unmarshal(raw, v) != nil {
		return false
	}
	shape, err := json.Marshal(v)
	return err == nil && exact(raw, shape)
}

type request struct {
	write
	binding, hold, action, effect, evidence string
	owner                                   Owner
	move                                    Release
	maximum                                 int64
}

func decode(op string, b []byte) (request, spi.ErrorCode) {
	var r request
	var valid bool
	switch op {
	case "capacity":
		var v capacityInput
		valid = parse(b, &v) && refs(v.BindingID)
		r.Scope, r.binding = v.Scope, v.BindingID
	case "reserve":
		var v reserveInput
		valid = parse(b, &v) && v.Owner.valid() && positive(v.MaximumMicros)
		r.write, r.owner, r.maximum = v.write, v.Owner, v.MaximumMicros
	case "release":
		var v releaseInput
		valid = parse(b, &v) && refs(v.ReservationID) && v.Transfer.valid()
		r.write, r.hold, r.move.Transfer = v.write, v.ReservationID, v.Transfer
	case "claim":
		var v claimInput
		valid = parse(b, &v) && refs(v.ReservationID, v.Release.ReleaseID) && v.Release.valid() && positive(v.Release.ReleaseGeneration)
		r.write, r.hold, r.move = v.write, v.ReservationID, v.Release
	case "effect":
		var v effectInput
		valid = parse(b, &v) && v.Owner.valid() && refs(v.ReservationID, v.ActionRef, v.EffectID)
		r.write, r.hold, r.owner, r.action, r.effect = v.write, v.ReservationID, v.Owner, v.ActionRef, v.EffectID
	case "commit":
		var v commitInput
		valid = parse(b, &v) && v.Owner.valid() && refs(v.ReservationID, v.EvidenceRef)
		r.write, r.hold, r.owner, r.evidence = v.write, v.ReservationID, v.Owner, v.EvidenceRef
	case "receipt":
		var v receiptInput
		valid = parse(b, &v) && v.Owner.valid()
		r.Scope, r.owner = v.Scope, v.Owner
	case "reconcile":
		valid = parse(b, &r.write)
	default:
		return r, spi.ErrUnsupportedOp
	}
	if !valid || !r.Scope.valid() || (op != "capacity" && op != "receipt" && !refs(r.RequestID)) {
		return r, spi.ErrInvalidParams
	}
	return r, ""
}
