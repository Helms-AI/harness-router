//go:build darwin || linux

package execution

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// The private profile contains public trust pins only. It cannot carry a
// grant, claim, signing credential, effect result or permission decision.
type enrollment struct {
	ID, IssuerID, InstallationID, ProjectID, MissionID, Revision, BudgetID, Currency string
	CeilingMicros                                                                    int64
}

type localProfile struct {
	Directory, Socket string
	PID               int
	Key               []byte
	Enrollment        enrollment
}

type authorityChannel struct {
	localProfile
	profilePath, deployment string
	original                []byte
	store                   os.FileInfo
}

type authorityRequest struct {
	Protocol, ID, DeploymentID string
	DeadlineMillis             int64
	Enrollment                 enrollment
	Caller                     clientIdentity
	Operation                  string
	Input                      json.RawMessage
}

type signedReply struct {
	Body      json.RawMessage
	Signature []byte
}

type signedBody struct {
	ExpiresMillis int64
	Value         json.RawMessage
}

type attestation struct{ Active, Metered, Fenced, Fresh bool }

type applied struct{ Applied bool }

type grantQuery struct {
	Scope     Scope
	Operation string
}

type evidenceQuery struct {
	Action      Action
	EvidenceRef string
}

func readProfile(path string) ([]byte, error) {
	if !privateParent(path) || !privatePath(path, 0600) {
		return nil, refused
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, refused
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFrame+1))
	if err != nil || len(data) > maxFrame {
		return nil, refused
	}
	return data, nil
}

func loadChannel(path, deployment string) (*authorityChannel, error) {
	b, err := readProfile(path)
	var p localProfile
	if err != nil || !parse(b, &p) || len(p.Key) != ed25519.PublicKeySize || p.PID <= 0 || !privateParent(p.Directory) || !privateParent(p.Socket) || !digest.MatchString(deployment) {
		return nil, refused
	}
	e := p.Enrollment
	if !refs(e.ID, e.IssuerID, e.InstallationID, e.ProjectID, e.MissionID, e.Revision, e.BudgetID) || !currency.MatchString(e.Currency) || !positive(e.CeilingMicros) {
		return nil, refused
	}
	return &authorityChannel{localProfile: p, profilePath: path, deployment: deployment, original: b}, nil
}

func (a *authorityChannel) storeCurrent() bool {
	path := filepath.Join(a.Directory, "execution.sqlite")
	fi, err := os.Lstat(path)
	return err == nil && a.store != nil && os.SameFile(fi, a.store) && privateParent(path) && privatePath(path, 0600)
}

func (a *authorityChannel) current() bool {
	if a.store != nil && !a.storeCurrent() {
		return false
	}
	raw, err := readProfile(a.profilePath)
	return err == nil && bytes.Equal(raw, a.original) && privateParent(a.Socket) && privatePath(a.Socket, os.ModeSocket|0600)
}

// Confirm peer credentials before sharing an action. The authority must
// independently authenticate the host and caller and revalidate the live
// grant and maximum at the sink. It signs the entire exchange. There is
// no retry, including after connection loss or an ambiguous effect.
func exchangeAuthority[I, O any](ctx context.Context, a *authorityChannel, operation string, input I, out *O) error {
	if !a.current() {
		return refused
	}
	ctx, cancel := context.WithTimeout(ctx, localTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	id, err := nonce()
	if err != nil {
		return refused
	}
	caller, ok := ctx.Value(clientKey{}).(clientIdentity)
	if !ok && operation != "enroll" {
		return refused
	}
	b, err := json.Marshal(input)
	if err != nil {
		return refused
	}
	request, err := json.Marshal(authorityRequest{"execution-authority@1", id, a.deployment, deadline.UnixMilli(), a.Enrollment, caller, operation, b})
	if err != nil {
		return refused
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", a.Socket)
	if err != nil {
		return refused
	}
	defer conn.Close()
	c, ok := conn.(*net.UnixConn)
	if !ok || c.SetDeadline(deadline) != nil {
		return refused
	}
	pid, err := peer(c)
	if err != nil || pid != a.PID || !a.current() || ctx.Err() != nil || writeFrame(c, request) != nil || c.CloseWrite() != nil {
		return refused
	}
	raw, err := readFrame(c)
	var reply signedReply
	if err != nil || !parse(raw, &reply) {
		return refused
	}
	message := append([]byte("execution-authority@1\n"), request...)
	message = append(message, 10)
	message = append(message, reply.Body...)
	if !ed25519.Verify(a.Key, message, reply.Signature) {
		return refused
	}
	var body signedBody
	if !parse(reply.Body, &body) || !parse(body.Value, out) || !a.current() || ctx.Err() != nil || body.ExpiresMillis <= time.Now().UnixMilli() || body.ExpiresMillis > deadline.UnixMilli() {
		return refused
	}
	return nil
}

func (a *authorityChannel) attested(ctx context.Context, enroll bool) bool {
	op := "status"
	if enroll {
		op = "enroll"
	}
	var v attestation
	return exchangeAuthority(ctx, a, op, struct{}{}, &v) == nil && v.Active && v.Fenced && v.Metered && v.Fresh == enroll
}

func (a *authorityChannel) Authorize(ctx context.Context, s Scope, op string) (Grant, error) {
	var g Grant
	e := a.Enrollment
	if s.ProviderID != localID || s.IssuerID != e.IssuerID || s.InstallationID != e.InstallationID || s.ProjectID != e.ProjectID ||
		s.MissionID != e.MissionID || s.Revision != e.Revision || s.BudgetID != e.BudgetID || s.Currency != e.Currency ||
		!a.attested(ctx, false) || exchangeAuthority(ctx, a, "authorize", grantQuery{s, op}, &g) != nil || g.CeilingMicros != e.CeilingMicros {
		return Grant{}, refused
	}
	return g, nil
}

func (a *authorityChannel) Apply(ctx context.Context, action Action) error {
	var v applied
	if exchangeAuthority(ctx, a, "apply", action, &v) != nil || !v.Applied {
		return refused
	}
	return nil
}

func (a *authorityChannel) Verify(ctx context.Context, action Action, ref string) (Commitment, error) {
	var v Commitment
	if exchangeAuthority(ctx, a, "verify", evidenceQuery{action, ref}, &v) != nil {
		return Commitment{}, refused
	}
	return v, nil
}

type activeHost struct {
	p  *Provider
	ch *authorityChannel
}

func (a *authorityChannel) identity() []byte {
	// Restart may change the process ID. The issuer key and enrollment cannot change.
	b, _ := json.Marshal(struct {
		Key        []byte
		Enrollment enrollment
	}{a.Key, a.Enrollment})
	return b
}

// ProvisionLocal is a separate explicit operation. Enrollment is one-use
// at the external authority. A lost acknowledgment is never auto-retried.
func ProvisionLocal(ctx context.Context, profile string) error {
	id, err := nonce()
	if err != nil {
		return refused
	}
	a, err := loadChannel(profile, id)
	if err != nil {
		return refused
	}
	if _, err = os.Lstat(a.Directory); !os.IsNotExist(err) || !a.attested(ctx, true) {
		return refused
	}
	if os.Mkdir(a.Directory, 0700) != nil || Initialize(a.Directory) != nil {
		return refused
	}
	p, err := Open(a.Directory, localID, a)
	if err != nil {
		return refused
	}
	defer p.Close()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return refused
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "CREATE TABLE enrollment (singleton INTEGER PRIMARY KEY CHECK(singleton=1), identity BLOB NOT NULL)"); err != nil {
		return refused
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO enrollment VALUES(1,?)", a.identity()); err != nil {
		return refused
	}
	e := a.Enrollment
	if _, err = tx.ExecContext(ctx, "INSERT INTO limits VALUES(?,?,?,0,0)", e.BudgetID, e.Currency, e.CeilingMicros); err != nil {
		return refused
	}
	return tx.Commit()
}

func (h *activeHost) bound(ctx context.Context) bool {
	a := h.ch
	if !a.storeCurrent() {
		return false
	}
	var valid bool
	e := a.Enrollment
	err := h.p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM enrollment,limits
 WHERE singleton=1 AND identity=? AND id=? AND currency=? AND ceiling=?)`, a.identity(), e.BudgetID, e.Currency, e.CeilingMicros).Scan(&valid)
	return err == nil && valid
}

func openActive(profile, deployment string) (*activeHost, error) {
	a, err := loadChannel(profile, deployment)
	if err != nil || !privatePath(a.Directory, os.ModeDir|0700) || !privatePath(filepath.Join(a.Directory, "execution.sqlite"), 0600) {
		return nil, refused
	}
	a.store, err = os.Lstat(filepath.Join(a.Directory, "execution.sqlite"))
	if err != nil {
		return nil, refused
	}
	p, err := Open(a.Directory, localID, a)
	if err != nil {
		return nil, refused
	}
	h := &activeHost{p, a}
	if !h.bound(context.Background()) {
		p.Close()
		return nil, refused
	}
	return h, nil
}

func (h *activeHost) ready(ctx context.Context) bool {
	return h.bound(ctx) && h.ch.attested(ctx, false)
}
