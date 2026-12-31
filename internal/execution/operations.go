package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/ryanhelms/harness-router/internal/spi"
)

type capacityResult struct {
	ledger
	BindingID      string `json:"bindingId"`
	AvailableSlots int64  `json:"availableSlots"`
	ObservedAt     string `json:"observedAt"`
	ExpiresAt      string `json:"expiresAt"`
}

type reserveResult struct {
	ledger
	RequestID     string `json:"requestId"`
	ReservationID string `json:"reservationId"`
	MaximumMicros int64  `json:"maximumMicros"`
}

type releaseResult struct {
	RequestID string  `json:"requestId"`
	Release   Release `json:"release"`
}

type claimResult struct {
	RequestID string `json:"requestId"`
	Owner     Owner  `json:"owner"`
}

type effectResult struct {
	RequestID string `json:"requestId"`
	EffectID  string `json:"effectId"`
	Owner     Owner  `json:"owner"`
}

type commitResult struct {
	ledger
	RequestID  string     `json:"requestId"`
	Commitment Commitment `json:"commitment"`
}

type receiptResult struct {
	Commitment Commitment `json:"commitment"`
}

type reconcileResult struct {
	ledger
	RequestID string `json:"requestId"`
	State     string `json:"state"`
	RecordRef string `json:"recordRef"`
}

func result[T any](v T) (json.RawMessage, spi.ErrorCode) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, spi.ErrUnavailable
	}
	return b, ""
}

func (t *transaction) process(ctx context.Context, op string, r request, host Authority) (json.RawMessage, spi.ErrorCode) {
	g, a := t.grant, &t.at
	if r.hold != "" && r.hold != a.Hold {
		return nil, conflict
	}
	switch op {
	case "capacity":
		if r.binding != g.Initial.BindingID && r.binding != g.Release.BindingID {
			return nil, spi.ErrPermissionDenied
		}
		return result(capacityResult{t.ledger, r.binding, g.AvailableSlots, time.Now().UTC().Format(time.RFC3339Nano), r.Scope.ExpiresAt})
	case "reconcile":
		v := reconcileResult{t.ledger, r.RequestID, "unknown", r.RequestID}
		err := t.QueryRowContext(ctx, "SELECT state,ref FROM requests WHERE run=? AND id=?", r.Scope.RunID, r.RequestID).Scan(&v.State, &v.RecordRef)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, spi.ErrUnavailable
		}
		return result(v)
	case "receipt":
		if a.Phase != "committed" || r.owner != a.Owner {
			return nil, conflict
		}
		proof, err := host.Verify(ctx, a.Action, a.Evidence)
		if err != nil || proof != a.Proof {
			return nil, spi.ErrPermissionDenied
		}
		return result(receiptResult{proof})
	}
	var exists bool
	if err := t.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM requests WHERE run=? AND id=?)", r.Scope.RunID, r.RequestID).Scan(&exists); err != nil {
		return nil, spi.ErrUnavailable
	}
	if exists {
		return nil, conflict
	}
	switch op {
	case "reserve":
		if g.AvailableSlots == 0 {
			return nil, spi.ErrPermissionDenied
		}
		if a.Phase != "" || r.owner != g.Initial || r.maximum != g.MaximumMicros || r.maximum > t.ledger.Ceiling-t.ledger.Spent-t.ledger.Reserved {
			return nil, conflict
		}
		*a = attempt{Scope: r.Scope, Hold: g.ReservationID, Initial: r.owner, Owner: r.owner,
			Maximum: r.maximum, Phase: "reserved", ActionRef: g.ActionRef, EffectID: g.EffectID,
		}
		if err := t.save(ctx, r.RequestID, a.Hold, "applied"); errors.Is(err, os.ErrExist) {
			return nil, conflict
		} else if err != nil || t.adjust(ctx, r.maximum, 0) != nil {
			return nil, spi.ErrUnavailable
		}
		return result(reserveResult{t.ledger, r.RequestID, a.Hold, r.maximum})
	case "release":
		m := g.Release
		if a.Phase != "reserved" || a.Owner != r.move.Previous || !g.SafeBoundary || r.move.Transfer != m.Transfer || !refs(m.ReleaseID) || !positive(m.ReleaseGeneration) || m.Previous.Fence >= maxInteger || m.DestinationID == a.Owner.OwnerID {
			return nil, conflict
		}
		a.Phase, a.Owner, a.Release = "released", Owner{}, m
		if t.save(ctx, r.RequestID, m.ReleaseID, "applied") != nil {
			return nil, spi.ErrUnavailable
		}
		return result(releaseResult{r.RequestID, m})
	case "claim":
		if a.Phase != "released" || r.move != a.Release || g.Release != a.Release || !g.SafeBoundary || g.AvailableSlots == 0 {
			return nil, conflict
		}
		a.Phase, a.Owner = "claimed", Owner{a.Release.DestinationID, a.Release.BindingID, a.Initial.Fence + 1}
		if t.save(ctx, r.RequestID, a.Owner.OwnerID, "applied") != nil {
			return nil, spi.ErrUnavailable
		}
		return result(claimResult{r.RequestID, a.Owner})
	case "effect":
		if (a.Phase != "claimed" && a.Phase != "reserved") || r.owner != a.Owner || r.action != g.ActionRef || r.effect != g.EffectID || g.AvailableSlots == 0 || (a.Phase == "claimed" && a.Release != g.Release) {
			return nil, conflict
		}
		a.Action = Action{a.Scope, a.Owner, a.Hold, r.RequestID, r.effect, r.action, a.Maximum}
		a.Phase = "pending"
		if t.save(ctx, r.RequestID, r.effect, "pending") != nil {
			return nil, spi.ErrUnavailable
		}
		return nil, ""
	case "commit":
		if a.Phase != "applied" || r.owner != a.Owner {
			return nil, conflict
		}
		proof, err := host.Verify(ctx, a.Action, r.evidence)
		if err != nil || proof.Owner != a.Owner || proof.IssuerID != a.Scope.IssuerID || !refs(proof.ReceiptRef, proof.SignatureRef) || !digest.MatchString(proof.MessageSHA256) || proof.ChargeMicros < 0 || proof.ChargeMicros > a.Maximum {
			return nil, conflict
		}
		a.Phase, a.Evidence, a.Proof = "committed", r.evidence, proof
		if t.adjust(ctx, -a.Maximum, proof.ChargeMicros) != nil || t.save(ctx, r.RequestID, proof.ReceiptRef, "applied") != nil {
			return nil, spi.ErrUnavailable
		}
		return result(commitResult{t.ledger, r.RequestID, proof})
	default:
		return nil, spi.ErrUnsupportedOp
	}
}
