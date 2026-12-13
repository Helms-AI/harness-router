package ingress

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sync"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

// A retained response is scoped to the calling harness and canonical directory.
// Each record is an independent snapshot, so expiry never leaves a broken chain.
// Storage limits apply to both retained snapshots and simultaneous captures.
const (
	historyTTL        = 30 * time.Minute
	historyEntryLimit = 8 << 20
	historyByteLimit  = 48 << 20
	historyCountLimit = 96
)

var errMissingHistory = errors.New("previous response unavailable in this workspace (expired, unretained or unknown)")

type historyScope struct{ harness, cwd string }
type historyKey struct {
	scope historyScope
	id    string
}
type historyOrigin struct {
	backend, tier, endpoint, protocol, model string
	private                                  bool
}
type historyRecord struct {
	origin  historyOrigin
	file    *os.File
	name    string // Windows may require removing the name after closing.
	key     [64]byte
	iv      [aes.BlockSize]byte
	sum     []byte
	size    int64
	expires time.Time
	readers int
	retired bool
}

func (r *historyRecord) close() {
	if r.file != nil {
		r.file.Close()
	}
	if r.name != "" {
		os.Remove(r.name)
	}
	clear(r.key[:])
}

type responseHistory struct {
	mu       sync.Mutex
	records  map[historyKey]*historyRecord
	inflight map[historyScope]int
	changed  chan struct{}
	done     chan struct{}
	writes   chan struct{}
	reads    chan struct{}
	used     int64
	timer    *time.Timer
	closed   bool
}

func newHistory() *responseHistory {
	return &responseHistory{records: make(map[historyKey]*historyRecord), inflight: make(map[historyScope]int), changed: make(chan struct{}), done: make(chan struct{}), writes: make(chan struct{}, 4), reads: make(chan struct{}, 4)}
}
func scopeOf(r *ir.Request) historyScope { return historyScope{r.Harness, r.Cwd} }
func retained(r *ir.Request) bool {
	v, set := r.Raw["store"].(bool)
	return r.Protocol == "responses" && (!set || v)
}
func (s *responseHistory) notifyLocked() { close(s.changed); s.changed = make(chan struct{}) }
func (s *responseHistory) begin(r *ir.Request) func() {
	if !retained(r) {
		return func() {}
	}
	scope := scopeOf(r)
	s.mu.Lock()
	s.inflight[scope]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.inflight[scope]--
		if s.inflight[scope] == 0 {
			delete(s.inflight, scope)
		}
		s.notifyLocked()
		s.mu.Unlock()
	}
}
func (s *responseHistory) discardLocked(k historyKey) {
	r := s.records[k]
	delete(s.records, k)
	s.used -= r.size
	r.retired = true
	if r.readers == 0 {
		r.close()
	}
}
func (s *responseHistory) expireLocked(now time.Time) {
	for k, r := range s.records {
		if !r.expires.After(now) {
			s.discardLocked(k)
		}
	}
}
func (s *responseHistory) scheduleLocked() {
	if s.timer != nil || len(s.records) == 0 || s.closed {
		return
	}
	var oldest time.Time
	for _, r := range s.records {
		if oldest.IsZero() || r.expires.Before(oldest) {
			oldest = r.expires
		}
	}
	s.timer = time.AfterFunc(time.Until(oldest), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.timer = nil
		s.expireLocked(time.Now())
		s.scheduleLocked()
	})
}
func (s *responseHistory) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	close(s.done)
	if s.timer != nil {
		s.timer.Stop()
	}
	for k := range s.records {
		s.discardLocked(k)
	}
	s.notifyLocked()
}

type encryptedSink struct {
	out     io.Writer
	stream  cipher.Stream
	buf     [32 << 10]byte
	written int64
}

func (s *encryptedSink) Write(p []byte) (int, error) {
	if int64(len(p)) > historyEntryLimit-s.written {
		return 0, errors.New("response history snapshot exceeds limit")
	}
	total := 0
	for len(p) > 0 {
		n := min(len(p), len(s.buf))
		s.stream.XORKeyStream(s.buf[:n], p[:n])
		m, err := s.out.Write(s.buf[:n])
		total += m
		s.written += int64(m)
		if err != nil {
			return total, err
		}
		if m != n {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}
func newRecord(o historyOrigin) (*historyRecord, cipher.Stream, hash.Hash, error) {
	r := &historyRecord{origin: o}
	if _, err := rand.Read(r.key[:]); err != nil {
		return nil, nil, nil, err
	}
	if _, err := rand.Read(r.iv[:]); err != nil {
		return nil, nil, nil, err
	}
	block, err := aes.NewCipher(r.key[:32])
	if err != nil {
		return nil, nil, nil, err
	}
	r.file, err = os.CreateTemp("", "harness-router-response-*.enc")
	if err != nil {
		return nil, nil, nil, err
	}
	if err = os.Remove(r.file.Name()); err != nil {
		r.name = r.file.Name()
	}
	return r, cipher.NewCTR(block, r.iv[:]), hmac.New(sha256.New, r.key[32:]), nil
}
func inputItems(input any) []any {
	if s, ok := input.(string); ok {
		return []any{ir.Object{"role": "user", "content": s}}
	}
	return ir.List(input)
}
func (s *responseHistory) save(ctx context.Context, r *ir.Request, id string, d router.Decision, backend string, m config.Model, output func(io.Writer) error) error {
	if !retained(r) {
		return nil
	}
	if id == "" || len(id) > 512 {
		return errMissingHistory
	}
	select {
	case s.writes <- struct{}{}:
		defer func() { <-s.writes }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return errors.New("history closed")
	}
	record, stream, mac, err := newRecord(historyOrigin{backend, d.Tier, m.URL, m.Protocol, m.Model, d.Private})
	if err != nil {
		return err
	}
	adopted := false
	defer func() {
		if !adopted {
			record.close()
		}
	}()
	dst := &encryptedSink{out: io.MultiWriter(record.file, mac), stream: stream}
	// Write individual request items followed by a sentinel. For streamed replies
	// the second document is emitted incrementally by the wire codec.
	enc := json.NewEncoder(dst)
	for _, v := range inputItems(r.Raw["input"]) {
		if v == nil {
			continue
		}
		if err = enc.Encode(v); err != nil {
			return err
		}
	}
	if err = enc.Encode(nil); err != nil {
		return err
	}
	if err = output(dst); err != nil {
		return err
	}
	record.size = dst.written
	record.sum = mac.Sum(nil)
	record.expires = time.Now().Add(historyTTL)
	k := historyKey{scopeOf(r), id}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("history closed")
	}
	if _, exists := s.records[k]; exists {
		s.discardLocked(k)
	}
	s.expireLocked(time.Now())
	for len(s.records) >= historyCountLimit || s.used+record.size > historyByteLimit {
		var victim historyKey
		var oldest time.Time
		for key, entry := range s.records {
			if oldest.IsZero() || entry.expires.Before(oldest) {
				victim = key
				oldest = entry.expires
			}
		}
		s.discardLocked(victim)
	}
	s.records[k] = record
	s.used += record.size
	adopted = true
	s.scheduleLocked()
	s.notifyLocked()
	return nil
}
func (s *responseHistory) acquire(ctx context.Context, key historyKey) (*historyRecord, error) {
	// A client may read response.completed and immediately issue a follow-up
	// while the sender is still publishing its encrypted terminal snapshot.
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		s.mu.Lock()
		r := s.records[key]
		if r != nil && r.expires.After(time.Now()) && !s.closed {
			r.readers++
			s.mu.Unlock()
			return r, nil
		}
		if s.closed || s.inflight[key.scope] == 0 {
			s.mu.Unlock()
			return nil, errMissingHistory
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-wait.Done():
			return nil, errMissingHistory
		case <-changed:
		}
	}
}
func (s *responseHistory) release(r *historyRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.readers--
	if r.retired && r.readers == 0 {
		r.close()
	}
}
func (r *historyRecord) read() ([]any, error) {
	block, err := aes.NewCipher(r.key[:32])
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, r.key[32:])
	encrypted := io.TeeReader(io.NewSectionReader(r.file, 0, r.size), mac)
	d := json.NewDecoder(cipher.StreamReader{R: encrypted, S: cipher.NewCTR(block, r.iv[:])})
	var inputs []any
	for {
		var item any
		if err = d.Decode(&item); err != nil {
			return nil, err
		}
		if item == nil {
			break
		}
		inputs = append(inputs, item)
	}
	var result struct {
		Output []any `json:"output"`
	}
	if err = d.Decode(&result); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF || !hmac.Equal(mac.Sum(nil), r.sum) {
		return nil, errors.New("invalid encrypted response snapshot")
	}
	for _, item := range result.Output {
		// Hidden reasoning state and provider-native references can be used only
		// through the originating opaque ID. Portable replay includes model
		// messages and calls with their original call_id.
		switch ir.Str(ir.Obj(item)["type"]) {
		case "message", "function_call":
			inputs = append(inputs, item)
		}
	}
	return inputs, nil
}

type priorTurn struct {
	origin historyOrigin
	prefix int
}

func (s *Server) restorePrevious(ctx context.Context, r *ir.Request) (*ir.Request, *priorTurn, error) {
	if r.Protocol != "responses" || r.Raw["previous_response_id"] == nil {
		return r, nil, nil
	}
	if r.Previous == "" || len(r.Previous) > 512 {
		return nil, nil, errMissingHistory
	}
	select {
	case s.history.reads <- struct{}{}:
		defer func() { <-s.history.reads }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	record, err := s.history.acquire(ctx, historyKey{scopeOf(r), r.Previous})
	if err != nil {
		return nil, nil, err
	}
	defer s.history.release(record)
	prefix, err := record.read()
	if err != nil {
		return nil, nil, errMissingHistory
	}
	turn := &priorTurn{origin: record.origin, prefix: len(prefix)}
	body := copyObject(r.Raw)
	body["input"] = append(prefix, inputItems(body["input"])...)
	delete(body, "previous_response_id")
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > 32<<20 {
		return nil, nil, fmt.Errorf("replayed request exceeds 32 MiB")
	}
	restored, err := ir.Parse("responses", raw, r.Harness, r.Cwd, r.Repo)
	if err != nil {
		return nil, nil, err
	}
	restored.Previous = r.Previous
	restored.LocalHistory = restored.LocalHistory || record.origin.private
	// Restore the verified origin even if the bounded routing-affinity table
	// evicted this branch or two successors raced the originating Commit call.
	s.Engine.RestoreOrigin(restored, router.Decision{Tier: record.origin.tier, Private: record.origin.private}, record.origin.backend)
	return restored, turn, nil
}
func copyObject(o ir.Object) ir.Object {
	c := make(ir.Object, len(o))
	for k, v := range o {
		c[k] = v
	}
	return c
}
func (p *priorTurn) wire(r *ir.Request, backend string, m config.Model) (*ir.Request, bool) {
	if p == nil {
		return r, false
	}
	if p.origin.backend != backend || p.origin.endpoint != m.URL || p.origin.model != m.Model || p.origin.protocol != "responses" || m.Protocol != "responses" {
		return r, true
	}
	request := *r
	request.Raw = copyObject(r.Raw)
	request.Raw["previous_response_id"] = r.Previous
	request.Raw["input"] = ir.List(r.Raw["input"])[p.prefix:]
	return &request, false
}
