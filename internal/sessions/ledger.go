package sessions

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	_ "modernc.org/sqlite"
)

func identifier(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func workspaceID(cwd string) (string, error) {
	if !filepath.IsAbs(cwd) {
		return "", ErrInvalid
	}
	p, err := filepath.EvalSymlinks(cwd)
	if err != nil || filepath.Clean(cwd) != p {
		return "", ErrInvalid
	}
	fi, err := os.Stat(p)
	if err != nil || !fi.IsDir() {
		return "", ErrInvalid
	}
	i, err := fileIdentity(p)
	if err != nil {
		return "", err
	}
	return p + "\x00" + i, nil
}

type ledger struct {
	intentKey []byte
	db        *sql.DB
	crypt     cipher.AEAD
	retain    time.Duration
}
type record struct {
	kind, id, workspace string
	value               any
}

func openLedger(home string, retain time.Duration) (*ledger, error) {
	if retain < 0 || retain > 30*24*time.Hour {
		return nil, ErrInvalid
	}
	dir := filepath.Join(home, "sessions")
	if err := config.EnsurePrivateDirectory(dir); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid session state directory")
	}
	path := filepath.Join(dir, "ledger.sqlite")
	if fi, err := os.Lstat(path); err == nil && (!fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0) {
		return nil, errors.New("invalid session ledger")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := url.Values{"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	l := &ledger{db: db, retain: retain}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS state(kind TEXT NOT NULL,id TEXT PRIMARY KEY,workspace TEXT NOT NULL,body TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS state_scope ON state(workspace,kind);
CREATE TABLE IF NOT EXISTS counter (id INTEGER PRIMARY KEY CHECK(id=1), reserved INTEGER NOT NULL);
INSERT OR IGNORE INTO counter VALUES(1,0);
CREATE TABLE IF NOT EXISTS replay(seq INTEGER PRIMARY KEY, sid TEXT NOT NULL, expires INTEGER NOT NULL, payload BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS replay_session ON replay(sid,seq);
CREATE INDEX IF NOT EXISTS replay_expiry ON replay(expires);`)
	if err == nil {
		l.intentKey, err = privateKey(filepath.Join(dir, "intent.key"))
	}
	if err == nil && retain > 0 {
		l.crypt, err = loadCipher(filepath.Join(dir, "replay.key"))
	}
	if err == nil {
		if retain > 0 {
			// Early ledgers recorded seconds. Normalize once on reopening them.
			_, err = db.Exec("UPDATE replay SET expires=expires*1000000000 WHERE expires BETWEEN 1 AND 9999999999")
			if err == nil {
				_, err = db.Exec("DELETE FROM replay WHERE expires <= ?", time.Now().UnixNano())
			}
		} else {
			_, err = db.Exec("DELETE FROM replay")
		}
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return l, nil
}

func privateKey(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		var key [32]byte
		if _, err = rand.Read(key[:]); err != nil {
			return nil, err
		}
		// Publish a complete key atomically. A crash or a concurrent first
		// open must never replace an existing key or leave a zero-length key.
		file, createErr := os.CreateTemp(filepath.Dir(path), ".new-session-key-*")
		if createErr != nil {
			return nil, createErr
		}
		defer os.Remove(file.Name())
		_, err = file.Write(key[:])
		if err == nil {
			err = file.Sync()
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
		if linkErr := os.Link(file.Name(), path); linkErr != nil && !os.IsExist(linkErr) {
			return nil, linkErr
		}
		fi, err = os.Lstat(path)
	}
	if err != nil || !fi.Mode().IsRegular() || !config.PrivateRegularFile(path) {
		return nil, errors.New("invalid session replay key")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid session replay key size")
	}
	return key, nil
}
func loadCipher(path string) (cipher.AEAD, error) {
	key, err := privateKey(path)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (l *ledger) save(records ...record) error {
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range records {
		body, e := json.Marshal(r.value)
		if e != nil {
			return e
		}
		_, e = tx.Exec("INSERT INTO state VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET body=excluded.body", r.kind, r.id, r.workspace, string(body))
		if e != nil {
			return e
		}
	}
	return tx.Commit()
}

func (l *ledger) reserve() (uint64, error) {
	var end uint64
	err := l.db.QueryRow("UPDATE counter SET reserved=reserved+65536 WHERE id=1 RETURNING reserved").Scan(&end)
	return end, err
}

func (l *ledger) journal(ev Event, limit int) error {
	if l.crypt == nil {
		return nil
	}
	plain, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	nonce := make([]byte, l.crypt.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	aad := []byte(fmt.Sprintf("%s/%d", ev.SessionID, ev.Seq))
	buf := l.crypt.Seal(nonce, nonce, plain, aad)
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO replay VALUES(?,?,?,?)", ev.Seq, ev.SessionID, ev.At.Add(l.retain).UnixNano(), buf); err != nil {
		return err
	}
	// Bound both lifetime and size for long-running producers.
	if _, err = tx.Exec("DELETE FROM replay WHERE sid=? AND seq <= (SELECT seq FROM replay WHERE sid=? ORDER BY seq DESC LIMIT 1 OFFSET ?)", ev.SessionID, ev.SessionID, limit); err != nil {
		return err
	}
	if ev.Seq%64 == 0 {
		if _, err = tx.Exec("DELETE FROM replay WHERE expires <= ?", time.Now().UnixNano()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
