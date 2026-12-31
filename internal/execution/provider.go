package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/ryanhelms/harness-router/internal/spi"
)

func denied(code spi.ErrorCode) (json.RawMessage, *spi.WireError) {
	return nil, &spi.WireError{Code: code, Message: "execution request refused"}
}

func (p *Provider) grant(ctx context.Context, op string, s Scope) (Grant, bool) {
	g, err := p.host.Authorize(ctx, s, op)
	expiry, e := time.Parse(time.RFC3339Nano, s.ExpiresAt)
	return g, err == nil && e == nil && time.Now().Before(expiry) && ctx.Err() == nil && g.Scope == s && s.ProviderID == p.id && g.Metered &&
		(!g.Uncertain || op == "reconcile") && positive(g.CeilingMicros) && positive(g.MaximumMicros) && g.Initial.valid() &&
		refs(g.ReservationID, g.ActionRef, g.EffectID) && g.AvailableSlots >= 0 && g.AvailableSlots <= maxInteger
}

func (p *Provider) current(ctx context.Context, op string, g Grant) bool {
	live, ok := p.grant(ctx, op, g.Scope)
	return ok && live == g
}

// Call accepts a single contract operation on an already authenticated,
// host-injected channel. No request can select the database or authority.
func (p *Provider) Call(ctx context.Context, op string, b json.RawMessage) (json.RawMessage, *spi.WireError) {
	if p == nil || p.host == nil {
		return denied(spi.ErrUnavailable)
	}
	if len(b) > 16384 {
		return denied(spi.ErrInvalidParams)
	}
	r, code := decode(op, b)
	if code != "" {
		return denied(code)
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return denied(spi.ErrUnavailable)
	}
	defer tx.Rollback()
	g, ok := p.grant(ctx, op, r.Scope)
	if !ok {
		return denied(spi.ErrPermissionDenied)
	}
	t := transaction{Tx: tx, grant: g}
	if err = t.load(ctx); errors.Is(err, os.ErrPermission) {
		return denied(spi.ErrPermissionDenied)
	} else if err != nil {
		return denied(spi.ErrUnavailable)
	}
	out, code := t.process(ctx, op, r, p.host)
	if code != "" {
		return denied(code)
	}
	if !p.current(ctx, op, g) {
		return denied(spi.ErrPermissionDenied)
	}
	if tx.Commit() != nil {
		return denied(spi.ErrUnavailable)
	}
	if op == "effect" {
		return p.apply(ctx, g, t.at.Action)
	}
	if !p.current(ctx, op, g) {
		return denied(spi.ErrPermissionDenied)
	}
	return out, nil
}

// The pending identity is durable before entering the protected sink.
// A crash or ambiguous outcome leaves the hold and pending identity intact.
// Only this invocation may cross the sink boundary. Never replay on recovery.
func (p *Provider) apply(ctx context.Context, g Grant, action Action) (json.RawMessage, *spi.WireError) {
	if !p.current(ctx, "effect", g) {
		return denied(spi.ErrPermissionDenied)
	}
	if err := p.host.Apply(ctx, action); err != nil {
		return denied(spi.ErrUnavailable)
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return denied(spi.ErrUnavailable)
	}
	defer tx.Rollback()
	t := transaction{Tx: tx, grant: g}
	if t.load(ctx) != nil || t.at.Phase != "pending" || t.at.Action != action || !p.current(ctx, "effect", g) {
		return denied(spi.ErrUnavailable)
	}
	t.at.Phase = "applied"
	data, err := json.Marshal(t.at)
	if err != nil {
		return denied(spi.ErrUnavailable)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE attempts SET data=? WHERE run=?", data, action.Scope.RunID); err != nil {
		return denied(spi.ErrUnavailable)
	}
	res, err := tx.ExecContext(ctx, "UPDATE requests SET state='applied' WHERE run=? AND id=? AND state='pending'", action.Scope.RunID, action.RequestID)
	if err != nil {
		return denied(spi.ErrUnavailable)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 || tx.Commit() != nil {
		return denied(spi.ErrUnavailable)
	}
	if !p.current(ctx, "effect", g) {
		return denied(spi.ErrPermissionDenied)
	}
	out, code := result(effectResult{action.RequestID, action.EffectID, action.Owner})
	if code != "" {
		return denied(code)
	}
	return out, nil
}

var _ spi.InjectedProvider = (*Provider)(nil)

func (p *Provider) ID() string { return p.id }

func (*Provider) ContractVersion() string { return "0.1.0" }

func (*Provider) Features() []string {
	return []string{"capacity", "reserve", "release", "claim", "effect", "commit", "receipt", "reconcile"}
}

func (*Provider) Priority() int { return 100 }

func (*Provider) Stage() string { return "default" }

func (p *Provider) InvokeRaw(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, error) {
	out, e := p.Call(ctx, op, params)
	if e != nil {
		return nil, e
	}
	return out, nil
}
