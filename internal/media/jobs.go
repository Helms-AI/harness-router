// Package media schedules local image jobs and returns workspace-scoped artifacts.
package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Helms-AI/harness-router/internal/config"
)

var (
	ErrInvalid     = errors.New("invalid image job")
	ErrUnavailable = errors.New("local image worker unavailable")
	ErrQueueFull   = errors.New("local image queue is full")
	ErrConflict    = errors.New("idempotency key already used for a different image request")
	ErrNotFound    = errors.New("image job or artifact not found")
)

const (
	maxOutstanding = 4        // one worker plus up to three waiting jobs
	maxPNG         = 24 << 20 // 2048² RGBA + PNG encoding overhead
)

type Request struct {
	workspace      string
	Candidates     []string `json:"candidates,omitempty"`
	retryOf        string
	Prompt         string `json:"prompt"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Size           int    `json:"size,omitempty"`
	Seed           int64  `json:"seed"`
	Retry          bool   `json:"retry,omitempty"`
	WorkType       string `json:"work_type,omitempty"`
	Model          string `json:"model,omitempty"`
	Harness        string `json:"harness,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type Job struct {
	RetryOf   string    `json:"retry_of,omitempty"`
	Attempts  int       `json:"attempts,omitempty"`
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Artifact  string    `json:"artifact,omitempty"`
	Error     string    `json:"error,omitempty"`
	Size      int       `json:"size"`
	Seed      int64     `json:"seed"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	WorkType  string    `json:"work_type,omitempty"`
	Model     string    `json:"model,omitempty"`
	Harness   string    `json:"harness,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

type record struct {
	Job
	RequestedModel string   `json:"requested_model,omitempty"`
	Candidates     []string `json:"candidates,omitempty"`
	Fingerprint    string   `json:"fingerprint"`
	Digest         string   `json:"digest,omitempty"`
}

type task struct {
	cancel     context.CancelFunc
	cancelled  bool
	publishing bool
	rec        record
	request    Request
	workspace  string
	dir        *os.File
}

type Manager struct {
	pool          warmWorkers
	indexMu       sync.Mutex
	indexes       map[string]*historyIndex
	indexesClosed bool
	home          string
	mu            sync.Mutex
	running       *task
	queue         []*task
	live          map[string]bool
	active        bool
	closed        bool
	lock          *os.File
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	check         func(string) bool
	run           func(context.Context, Request, io.Writer) error
	timeout       time.Duration // fixed deadline override, when nonzero
}

func New(home string) *Manager {
	m := &Manager{home: home, live: make(map[string]bool)}
	m.check = m.installed
	m.run = m.runWorker
	return m
}

// Ready preserves the original Ming installation check for existing callers.
func (m *Manager) Ready() bool { return m.ReadyFor(config.MingModelID) }

func (m *Manager) ReadyFor(id string) bool {
	_, known := config.ImageModel(id)
	return known && m.check(id)
}

func (m *Manager) Available(id string, model config.Model) bool {
	return model.Capability() != config.ImageGeneration || m.ReadyFor(id)
}

func digest(data []byte) string {
	d := sha256.Sum256(data)
	return hex.EncodeToString(d[:])
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && id == strings.ToLower(id)
}

func jobID(workspace, key string) (string, error) {
	if key != "" {
		return digest([]byte(workspace + "\x00" + key))[:32], nil
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func cleanText(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func normalize(r *Request) error {
	if r.WorkType == "" {
		r.WorkType = "image"
	}
	if r.Model == "" {
		r.Model = config.MingModelID
		if len(r.Candidates) > 0 {
			r.Model = r.Candidates[0]
		}
	}
	if r.Size == 0 {
		w, ok := config.ImageWorker(r.Model)
		if !ok {
			return ErrInvalid
		}
		r.Size = w.SquareSizes[0]
		if w.SupportsSize(1024) {
			r.Size = 1024
		}
	}
	if len(r.Candidates) == 0 {
		r.Candidates = []string{r.Model}
	}
	if len(r.Candidates) > 8 || r.Candidates[0] != r.Model {
		return ErrInvalid
	}
	for i, id := range r.Candidates {
		worker, ok := config.ImageWorker(id)
		if !ok || !worker.SupportsSize(r.Size) || slices.Contains(r.Candidates[:i], id) {
			return ErrInvalid
		}
	}
	if strings.TrimSpace(r.Prompt) == "" || !utf8.ValidString(r.Prompt) || len(r.Prompt) > 12288 ||
		strings.IndexByte(r.Prompt, 0) >= 0 || r.Seed < 0 || r.Seed > 1<<32-1 ||
		!cleanText(r.IdempotencyKey, 256) || !cleanText(r.WorkType, 64) ||
		!cleanText(r.Harness, 96) || !cleanText(r.Reason, 512) {
		return ErrInvalid
	}
	return nil
}

func (m *Manager) recordDir(workspace string) string {
	return filepath.Join(m.home, "media", "jobs", digest([]byte(workspace)))
}

func (m *Manager) checkRecordDir(workspace string, create bool) error {
	dir := m.home
	for _, component := range []string{"media", "jobs", digest([]byte(workspace))} {
		dir = filepath.Join(dir, component)
		if create {
			if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
				return err
			}
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
			return ErrUnavailable
		}
	}
	return nil
}

func (m *Manager) write(workspace string, r record) error {
	dir := m.recordDir(workspace)
	_, before := os.Lstat(dir)
	if err := m.checkRecordDir(workspace, true); err != nil {
		return err
	}
	if r.Status == "queued" {
		idx, err := m.index(workspace, os.IsNotExist(before))
		if err != nil {
			return err
		}
		if err = idx.add(r); err != nil {
			return err
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return config.Atomic(filepath.Join(dir, r.ID+".json"), data, 0600)
}

func (m *Manager) readRaw(workspace, id string) (record, error) {
	var r record
	if !validID(id) {
		return r, ErrNotFound
	}
	if err := m.checkRecordDir(workspace, false); err != nil {
		if os.IsNotExist(err) {
			return r, ErrNotFound
		}
		return r, err
	}
	path := filepath.Join(m.recordDir(workspace), id+".json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 8192 {
		return r, ErrUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return r, ErrUnavailable
	}
	b, err := io.ReadAll(io.LimitReader(file, 8193))
	if err != nil {
		return r, err
	}
	if len(b) > 8192 || json.Unmarshal(b, &r) != nil || r.ID != id {
		return record{}, ErrUnavailable
	}
	return r, nil
}
func (m *Manager) read(workspace, id string) (record, error) {
	r, err := m.readRaw(workspace, id)
	if err != nil {
		return record{}, err
	}
	return m.reconcile(workspace, r, m.live[id], m.lock != nil), nil
}
func (m *Manager) reconcile(workspace string, r record, live, owned bool) record {
	if (r.Status == "queued" || r.Status == "running" || r.Status == "cancelling") && !live {
		if !owned {
			// Another process may be reading while the singleton is working.
			probe, err := lockManager(m.home)
			if err != nil {
				return r
			}
			probe.Close()
		}
		if r.Status == "cancelling" {
			r.Status = "cancelled"
			r.Error = ""
			return r
		}
		// Prompts stay in memory. A restarted daemon recovers a completed
		// publication or reports interruption so the caller can replay it.
		r.Status = "failed"
		r.Error = "Generation interrupted. Retry the original request."
		if r.Digest != "" {
			if f, err := verifiedArtifact(workspace, r.ID, r.Digest); err == nil {
				f.Close()
				r.Status = "succeeded"
				r.Error = ""
				r.Artifact = artifactName(r.ID)
			}
		}
	}
	return r
}

func (m *Manager) Submit(workspace string, req Request) (Job, error) {
	req.workspace = workspace
	req.Candidates = slices.Clone(req.Candidates)
	if err := normalize(&req); err != nil {
		return Job{}, err
	}
	dir, err := openWorkspace(workspace)
	if err != nil {
		return Job{}, ErrInvalid
	}
	retain := false
	defer func() {
		if !retain {
			dir.Close()
		}
	}()
	id, err := jobID(workspace, req.IdempotencyKey)
	if err != nil {
		return Job{}, err
	}
	// Routing explanations can change between retries. Only generation
	// inputs determine whether two requests using the same key match.
	fingerprint := requestFingerprint(req)
	m.mu.Lock()
	defer m.mu.Unlock()
	defer func() {
		if !m.active {
			m.releaseLock()
		}
	}()
	if m.closed {
		return Job{}, ErrUnavailable
	}
	// Serialize the disk lookup with publishers in other processes.
	// Read-only duplicate lookups still succeed during an active job.
	if m.lock == nil && slices.ContainsFunc(req.Candidates, m.ReadyFor) {
		m.lock, _ = lockManager(m.home)
	}
	r, err := m.read(workspace, id)
	if err == nil {
		if r.Fingerprint != fingerprint {
			return Job{}, ErrConflict
		}
		if !req.Retry || r.Status != "failed" {
			return r.Job, nil
		}
	} else if !errors.Is(err, ErrNotFound) {
		return Job{}, err
	}
	if m.lock == nil || !slices.ContainsFunc(req.Candidates, m.ReadyFor) {
		return Job{}, ErrUnavailable
	}
	if len(m.live) >= maxOutstanding {
		return Job{}, ErrQueueFull
	}
	now := time.Now().UTC()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	r = record{Job: Job{ID: id, Status: "queued", Size: req.Size, Seed: req.Seed, CreatedAt: r.CreatedAt, UpdatedAt: now,
		WorkType: req.WorkType, Model: req.Model, Harness: req.Harness, Reason: req.Reason, RetryOf: req.retryOf}, Fingerprint: fingerprint, RequestedModel: req.Model, Candidates: slices.Clone(req.Candidates)}
	if err = m.write(workspace, r); err != nil {
		return Job{}, err
	}
	retain = true
	m.queue = append(m.queue, &task{rec: r, request: req, workspace: workspace, dir: dir})
	m.live[id] = true
	if !m.active {
		ctx, cancel := context.WithCancel(context.Background())
		m.active = true
		m.cancel = cancel
		m.wg.Add(1)
		go m.work(ctx)
	}
	return r.Job, nil
}

func (m *Manager) work(ctx context.Context) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		if len(m.queue) == 0 {
			m.active = false
			m.releaseLock()
			m.cancel()
			m.cancel = nil
			m.mu.Unlock()
			return
		}
		t := m.queue[0]
		m.queue[0] = nil
		m.queue = m.queue[1:]
		taskCtx, taskCancel := context.WithCancel(ctx)
		m.running = t
		t.cancel = taskCancel
		t.rec.Status = "running"
		t.rec.UpdatedAt = time.Now().UTC()
		err := m.write(t.workspace, t.rec)
		m.mu.Unlock()
		if err == nil {
			err = m.generate(taskCtx, t)
		}
		taskCancel()
		m.mu.Lock()
		m.running = nil
		if t.cancelled {
			t.rec.Status = "cancelled"
			t.rec.Artifact = ""
			t.rec.Error = ""
		} else if err != nil {
			t.rec.Status = "failed"
			t.rec.Artifact = ""
			t.rec.Error = "Local image generation failed."
			if errors.Is(err, context.Canceled) {
				t.rec.Error = "Generation interrupted. Retry the original request."
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.rec.Error = "Local image generation timed out."
			}
		} else {
			t.rec.Status = "succeeded"
			t.rec.Artifact = artifactName(t.rec.ID)
		}
		t.rec.UpdatedAt = time.Now().UTC()
		// If final persistence fails, read() reconciles the previously
		// stored digest with the artifact that was atomically published.
		_ = m.write(t.workspace, t.rec)
		delete(m.live, t.rec.ID)
		t.dir.Close()
		m.mu.Unlock()
	}
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > maxPNG-b.Len() {
		return 0, ErrInvalid
	}
	return b.Buffer.Write(p)
}

func (m *Manager) renderTimeout(req Request) time.Duration {
	if m.timeout != 0 {
		return m.timeout
	}
	if req.Model == config.Flux3ModelID && req.Size == 2048 {
		return 15 * time.Minute
	}
	return 5 * time.Minute
}

func (m *Manager) generate(parent context.Context, t *task) error {
	var result []byte
	var last error
	for _, id := range t.request.Candidates {
		if err := parent.Err(); err != nil {
			return err
		}
		if !m.ReadyFor(id) {
			continue
		}
		req := t.request
		req.Model = id
		m.mu.Lock()
		if parent.Err() != nil {
			m.mu.Unlock()
			return parent.Err()
		}
		t.rec.Model = id
		t.rec.Attempts++
		t.rec.UpdatedAt = time.Now().UTC()
		last = m.write(t.workspace, t.rec)
		m.mu.Unlock()
		if last != nil {
			return last
		}
		result, last = m.render(parent, req)
		if last == nil {
			break
		}
	}
	if last != nil {
		return last
	}
	if result == nil {
		return ErrUnavailable
	}
	if !sameWorkspace(t.workspace, t.dir) {
		return ErrInvalid
	}
	checksum := digest(result)
	m.mu.Lock()
	if err := parent.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	// Cancellation and publication have one commit point. A failure beyond
	// this point is reconciled from the digest; no successor may rerender.
	t.publishing = true
	t.rec.Digest = checksum
	err := m.write(t.workspace, t.rec)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return publish(t.dir, t.rec.ID, result)
}
func (m *Manager) render(parent context.Context, req Request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, m.renderTimeout(req))
	defer cancel()
	var b limitedBuffer
	if err := m.run(ctx, req, struct{ io.Writer }{&b}); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b.Bytes()))
	if err != nil || cfg.Width != req.Size || cfg.Height != req.Size {
		return nil, ErrInvalid
	}
	if _, err = png.Decode(bytes.NewReader(b.Bytes())); err != nil {
		return nil, ErrInvalid
	}
	return b.Bytes(), nil
}

func (m *Manager) Get(workspace, id string) (Job, error) {
	dir, err := openWorkspace(workspace)
	if err != nil {
		return Job{}, ErrNotFound
	}
	dir.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.read(workspace, id)
	return r.Job, err
}

func (m *Manager) List(workspace string) ([]Job, error) {
	rows := []Job{}
	after := ""
	for {
		page, err := m.Page(workspace, after, 250)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page.Jobs...)
		if page.Next == "" {
			return rows, nil
		}
		after = page.Next
	}
}

func (m *Manager) OpenArtifact(workspace, id string) (*os.File, error) {
	if !validID(id) {
		return nil, ErrNotFound
	}
	if dir, err := openWorkspace(workspace); err != nil {
		return nil, ErrNotFound
	} else {
		dir.Close()
	}
	m.mu.Lock()
	r, err := m.read(workspace, id)
	m.mu.Unlock()
	if err != nil || r.Status != "succeeded" || r.Digest == "" {
		return nil, ErrNotFound
	}
	return verifiedArtifact(workspace, id, r.Digest)
}

func artifactName(id string) string { return "harness-image-" + id + ".png" }

func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.pool.close()
	m.mu.Lock()
	m.releaseLock()
	m.mu.Unlock()
	m.indexMu.Lock()
	m.indexesClosed = true
	indexes := m.indexes
	m.indexes = nil
	m.indexMu.Unlock()
	for _, idx := range indexes {
		idx.db.Close()
	}
}

func (m *Manager) releaseLock() {
	if m.lock != nil && !m.pool.active.Load() {
		m.lock.Close()
		m.lock = nil
	}
}

func requestFingerprint(r Request) string {
	return digest([]byte(fmt.Sprintf("%d\x00%d\x00%s\x00%s", r.Size, r.Seed, r.Model, r.Prompt)))
}

// Cancel requires an exact workspace. Repeated cancellation is idempotent.
func (m *Manager) Cancel(workspace, id string) (Job, error) {
	dir, err := openWorkspace(workspace)
	if err != nil {
		return Job{}, ErrNotFound
	}
	dir.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.read(workspace, id)
	if err != nil {
		return Job{}, err
	}
	switch rec.Status {
	case "cancelled", "cancelling":
		return rec.Job, nil
	case "queued", "running":
	default:
		return Job{}, ErrConflict
	}
	for i, t := range m.queue {
		if t.workspace == workspace && t.rec.ID == id {
			rec.Status = "cancelled"
			rec.UpdatedAt = time.Now().UTC()
			if err = m.write(workspace, rec); err != nil {
				return Job{}, err
			}
			m.queue = slices.Delete(m.queue, i, i+1)
			delete(m.live, id)
			t.dir.Close()
			return rec.Job, nil
		}
	}
	if t := m.running; t != nil && t.workspace == workspace && t.rec.ID == id && !t.publishing {
		rec.Status = "cancelling"
		rec.UpdatedAt = time.Now().UTC()
		if err = m.write(workspace, rec); err != nil {
			return Job{}, err
		}
		t.cancelled = true
		t.cancel()
		return rec.Job, nil
	}
	return Job{}, ErrConflict
}

// Retry creates a new receipt, preserving the original. Only a fingerprint
// of the prompt is retained, so callers resubmit the original literal text.
func (m *Manager) Retry(workspace, id, key, prompt string) (Job, error) {
	if !validID(id) || key == "" || !cleanText(key, 256) || strings.TrimSpace(prompt) == "" || len(prompt) > 12288 {
		return Job{}, ErrInvalid
	}
	dir, err := openWorkspace(workspace)
	if err != nil {
		return Job{}, ErrNotFound
	}
	dir.Close()
	m.mu.Lock()
	rec, err := m.read(workspace, id)
	m.mu.Unlock()
	if err != nil {
		return Job{}, err
	}
	if rec.Status != "failed" && rec.Status != "cancelled" {
		return Job{}, ErrConflict
	}
	model := rec.RequestedModel
	if model == "" {
		model = rec.Model
	}
	req := Request{Model: model, Candidates: rec.Candidates, Size: rec.Size, Seed: rec.Seed, WorkType: rec.WorkType, Harness: rec.Harness, Reason: rec.Reason, Prompt: prompt, IdempotencyKey: "retry-" + digest([]byte(id+"\x00"+key)), retryOf: id}
	if requestFingerprint(req) != rec.Fingerprint {
		return Job{}, ErrConflict
	}
	return m.Submit(workspace, req)
}
