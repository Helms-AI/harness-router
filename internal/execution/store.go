package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"

	"github.com/ryanhelms/harness-router/internal/config"
	_ "modernc.org/sqlite"
)

type Provider struct {
	db   *sql.DB
	host Authority
	id   string
}

// Initialize provisions a fresh authority store. Reconnecting clients must
// use Open, which refuses to reset lost state or create a replacement store.
func Initialize(dir string) error {
	if !filepath.IsAbs(dir) {
		return os.ErrInvalid
	}
	if err := config.EnsurePrivateDirectory(dir); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "execution.sqlite"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	db, err := connect(dir)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`BEGIN IMMEDIATE;
 CREATE TABLE limits (id TEXT PRIMARY KEY, currency TEXT NOT NULL, ceiling INTEGER NOT NULL, reserved INTEGER NOT NULL, spent INTEGER NOT NULL,
 CHECK(ceiling>0 AND spent>=0 AND reserved>=0 AND reserved<=ceiling-spent));
 CREATE TABLE attempts (
   installation TEXT NOT NULL, project TEXT NOT NULL, mission TEXT NOT NULL,
   revision TEXT NOT NULL, assignment TEXT NOT NULL, attempt INTEGER NOT NULL,
   run TEXT UNIQUE NOT NULL, hold TEXT UNIQUE NOT NULL, data BLOB NOT NULL,
   PRIMARY KEY(installation,project,mission,revision,assignment,attempt));
 CREATE TABLE requests (run TEXT NOT NULL, id TEXT NOT NULL, state TEXT NOT NULL, ref TEXT NOT NULL, PRIMARY KEY(run,id));
 PRAGMA user_version=2;
 COMMIT;`)
	return err
}

func connect(dir string) (*sql.DB, error) {
	path := filepath.Join(dir, "execution.sqlite")
	if !filepath.IsAbs(dir) || !config.PrivateRegularFile(path) {
		return nil, os.ErrPermission
	}
	if err := config.EnsurePrivateDirectory(dir); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	u.RawQuery = url.Values{"mode": {"rw"}, "_txlock": {"immediate"}, "_pragma": {"busy_timeout(5000)", "synchronous(FULL)"}}.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func Open(dir, id string, host Authority) (*Provider, error) {
	if host == nil || !refs(id) {
		return nil, os.ErrPermission
	}
	db, err := connect(dir)
	if err != nil {
		return nil, err
	}
	var version int
	if db.QueryRow("PRAGMA user_version").Scan(&version) != nil || version != 2 {
		db.Close()
		return nil, os.ErrInvalid
	}
	return &Provider{db, host, id}, nil
}

func (p *Provider) Close() error { return p.db.Close() }

type ledger struct {
	Ceiling  int64 `json:"ceilingMicros"`
	Reserved int64 `json:"reservedMicros"`
	Spent    int64 `json:"spentMicros"`
}

type attempt struct {
	Scope                     Scope
	Hold, ActionRef, EffectID string
	Initial, Owner            Owner
	Maximum                   int64
	Phase                     string
	Release                   Release
	Action                    Action
	Evidence                  string
	Proof                     Commitment
}

type transaction struct {
	*sql.Tx
	grant  Grant
	at     attempt
	ledger ledger
}

func (t *transaction) load(ctx context.Context) error {
	g := t.grant
	var currency string
	err := t.QueryRowContext(ctx, "SELECT currency, ceiling, reserved, spent FROM limits WHERE id=?", g.Scope.BudgetID).Scan(&currency, &t.ledger.Ceiling, &t.ledger.Reserved, &t.ledger.Spent)
	if errors.Is(err, sql.ErrNoRows) {
		t.ledger.Ceiling = g.CeilingMicros
	} else if err != nil {
		return err
	} else if currency != g.Scope.Currency || t.ledger.Ceiling != g.CeilingMicros {
		return os.ErrPermission
	}
	var data []byte
	err = t.QueryRowContext(ctx, "SELECT data FROM attempts WHERE run=?", g.Scope.RunID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, &t.at); err != nil {
		return err
	}
	a := t.at
	if a.Scope != g.Scope || a.Hold != g.ReservationID || a.Initial != g.Initial || a.Maximum != g.MaximumMicros ||
		a.ActionRef != g.ActionRef || a.EffectID != g.EffectID || a.Phase == "" {
		return os.ErrPermission
	}
	return nil
}

func (t *transaction) save(ctx context.Context, id, ref, state string) error {
	a := t.at
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// Only a reservation can create an attempt. Changing accounts, grants,
	// runs or holds must never create parallel ownership of the same attempt.
	var res sql.Result
	if a.Phase == "reserved" {
		s := a.Scope
		res, err = t.ExecContext(ctx, `INSERT INTO attempts
 (installation,project,mission,revision,assignment,attempt,run,hold,data)
 VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			s.InstallationID, s.ProjectID, s.MissionID, s.Revision, s.AssignmentID, s.Attempt, s.RunID, a.Hold, data)
	} else {
		res, err = t.ExecContext(ctx, "UPDATE attempts SET data=? WHERE run=? AND hold=?", data, a.Scope.RunID, a.Hold)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return os.ErrExist
	}
	_, err = t.ExecContext(ctx, "INSERT INTO requests(run,id,state,ref) VALUES(?,?,?,?)", a.Scope.RunID, id, state, ref)
	return err
}

func (t *transaction) adjust(ctx context.Context, reserve, spend int64) error {
	s := t.grant.Scope
	l := &t.ledger
	l.Reserved += reserve
	l.Spent += spend
	_, err := t.ExecContext(ctx, `INSERT INTO limits(id,currency,ceiling,reserved,spent) VALUES(?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET reserved=excluded.reserved,spent=excluded.spent`, s.BudgetID, s.Currency, l.Ceiling, l.Reserved, l.Spent)
	return err
}
