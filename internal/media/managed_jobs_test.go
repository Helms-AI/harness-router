//go:build darwin || linux

package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
)

func TestFallbackAndRecoverableCancellation(t *testing.T) {
	dir, other := testDir(t), testDir(t)
	started := make(chan struct{})
	var first sync.Once
	var mu sync.Mutex
	rendered := []string{}
	m := mockManager(t, func(ctx context.Context, r Request, w io.Writer) error {
		mu.Lock()
		rendered = append(rendered, r.Model)
		mu.Unlock()
		if r.Prompt == "cancel me" {
			held := false
			first.Do(func() { held = true; close(started) })
			if held {
				<-ctx.Done()
				return ctx.Err()
			}
		}
		if r.Model == config.MingModelID && r.Prompt == "fallback" {
			_, err := w.Write([]byte("bad image"))
			return err
		}
		return renderTestImage(ctx, r, w)
	})
	orig, err := m.Submit(dir, Request{Prompt: "cancel me", IdempotencyKey: "start", Model: config.MingModelID})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	next, err := m.Submit(dir, Request{Prompt: "fallback", IdempotencyKey: "other", Model: config.MingModelID, Candidates: []string{config.MingModelID, config.Flux3ModelID}})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := m.Submit(dir, Request{Prompt: "queued", IdempotencyKey: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if q, err := m.Cancel(dir, queued.ID); err != nil || q.Status != "cancelled" {
		t.Fatal(q, err)
	}
	if _, err = m.Cancel(other, orig.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("foreign cancel", err)
	}
	if _, err = m.Cancel(dir, orig.ID); err != nil {
		t.Fatal(err)
	}
	cancelled := waitStatus(t, m, dir, orig.ID, "cancelled")
	if cancelled.Artifact != "" {
		t.Fatal(cancelled)
	}
	done := waitStatus(t, m, dir, next.ID, "succeeded")
	if done.Model != config.Flux3ModelID || done.Attempts != 2 || done.ID != next.ID {
		t.Fatal("wrong fallback receipt", done)
	}
	reopened, err := m.OpenArtifact(dir, done.ID)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
	if _, err = m.Retry(dir, orig.ID, "retry", "different prompt"); !errors.Is(err, ErrConflict) {
		t.Fatal("wrong prompt allowed", err)
	}
	a, err := m.Retry(dir, orig.ID, "retry", "cancel me")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Retry(dir, orig.ID, "retry", "cancel me")
	if err != nil || a.ID != b.ID || a.ID == orig.ID || a.RetryOf != orig.ID {
		t.Fatal(a, b, err)
	}
	waitStatus(t, m, dir, a.ID, "succeeded")
	history, err := m.Page(dir, "", 50)
	if err != nil || len(history.Jobs) != 4 {
		t.Fatal(history, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(rendered, []string{config.MingModelID, config.MingModelID, config.Flux3ModelID, config.MingModelID}) {
		t.Fatal(rendered)
	}
}

func TestJobIndexBoundedPagesAndLegacyMigration(t *testing.T) {
	dir := testDir(t)
	m := New(testDir(t))
	defer m.Close()
	if err := m.checkRecordDir(dir, true); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	idx, err := m.index(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := idx.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 10000; n++ {
		id := fmt.Sprintf("%032x", n)
		created := base.Add(time.Duration(n) * time.Nanosecond)
		if _, err = tx.Exec("INSERT INTO records(id,created) VALUES(?,?)", id, created.UnixNano()); err != nil {
			t.Fatal(err)
		}
		if n >= 9899 {
			r := record{Job: Job{ID: id, Status: "succeeded", CreatedAt: created}}
			data, _ := json.Marshal(r)
			if err = os.WriteFile(filepath.Join(m.recordDir(dir), id+".json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Any unbounded traversal of all historical records would hit this invalid
	// older entry. A terminal history page must also finish with queue.mu held.
	if err = os.WriteFile(filepath.Join(m.recordDir(dir), fmt.Sprintf("%032x.json", 1)), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	out := make(chan Page, 1)
	errs := make(chan error, 1)
	go func() { p, e := m.Page(dir, "", 50); out <- p; errs <- e }()
	var first Page
	select {
	case first = <-out:
		m.mu.Unlock()
	case <-time.After(3 * time.Second):
		m.mu.Unlock()
		t.Fatal("page blocked on the queue lock")
	}
	if err = <-errs; err != nil || len(first.Jobs) != 50 || first.Jobs[0].ID != fmt.Sprintf("%032x", 9999) || first.Next == "" {
		t.Fatal(first, err)
	}
	second, err := m.Page(dir, first.Next, 50)
	if err != nil || second.Jobs[0].ID != fmt.Sprintf("%032x", 9949) {
		t.Fatal(second, err)
	}
	if _, e := m.Page(testDir(t), first.Next, 50); !errors.Is(e, ErrInvalid) {
		t.Fatal("foreign cursor", e)
	}
	var plan string
	if err := idx.db.QueryRow("EXPLAIN QUERY PLAN SELECT created,id FROM records WHERE (created,id)<(?,?) ORDER BY created DESC,id DESC LIMIT 51", base.UnixNano(), "").Scan(new(int), new(int), new(int), &plan); err != nil || !strings.Contains(plan, "records_created") {
		t.Fatal(plan, err)
	}
	old := testDir(t)
	if err = m.checkRecordDir(old, true); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	rec := record{Job: Job{ID: id, Status: "failed", CreatedAt: base}}
	data, _ := json.Marshal(rec)
	if err = os.WriteFile(filepath.Join(m.recordDir(old), id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	migrated, err := m.Page(old, "", 50)
	if err != nil || len(migrated.Jobs) != 1 || migrated.Jobs[0].ID != id {
		t.Fatal(migrated, err)
	}
}

func TestWarmWorkerHelper(t *testing.T) {
	if os.Getenv("ROUTER_WARM_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		fmt.Print("{\"v\":1,\"length\":3,\"peak_bytes\":200}\nPNG")
	}
	os.Exit(0)
}
func TestWarmWorkersReuseUnloadSwitchAndRestart(t *testing.T) {
	m := New(testDir(t))
	defer m.Close()
	m.pool.idle = 80 * time.Millisecond
	m.pool.start = func(r Request) (*warmProcess, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWarmWorkerHelper$")
		cmd.Env = append(os.Environ(), "ROUTER_WARM_HELPER=1")
		in, e := cmd.StdinPipe()
		if e != nil {
			return nil, e
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			return nil, e
		}
		if e = cmd.Start(); e != nil {
			return nil, e
		}
		return &warmProcess{id: r.Model, cmd: cmd, in: in, out: bufio.NewReader(out)}, nil
	}
	var dest bytes.Buffer
	for n := range 5 {
		if e := m.renderWarm(context.Background(), Request{Model: "one", Prompt: strconv.Itoa(n)}, &dest); e != nil {
			t.Fatal(e)
		}
	}
	if m.pool.starts != 1 || dest.String() != strings.Repeat("PNG", 5) {
		t.Fatal("reused worker", m.pool.starts, dest.String())
	}
	if e := m.renderWarm(context.Background(), Request{Model: "two"}, &dest); e != nil || m.pool.starts != 2 {
		t.Fatal(e)
	}
	m.pool.mu.Lock()
	m.pool.proc.cmd.Process.Kill()
	m.pool.mu.Unlock()
	if e := m.renderWarm(context.Background(), Request{Model: "two"}, &dest); e != nil || m.pool.starts != 3 {
		t.Fatal("worker crash recovery", e, m.pool.starts)
	}
	for deadline := time.Now().Add(2 * time.Second); m.pool.active.Load() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if m.pool.active.Load() {
		t.Fatal("idle worker kept its process")
	}
}

type thirdImageBackend struct{}

func (thirdImageBackend) Ready(string) bool { return true }
func (thirdImageBackend) Render(ctx context.Context, home string, r Request, out io.Writer) error {
	return renderTestImage(ctx, r, out)
}
func TestRegisterThirdImageBackendThroughQueue(t *testing.T) {
	id := fmt.Sprintf("trusted/fixture-%d", time.Now().UnixNano())
	if err := RegisterWorker(config.ImageWorkerCapability{Version: 1, ID: id, Protocol: "trustedfixture", WireModel: "fixture/image", SquareSizes: []int{512}}, thirdImageBackend{}); err != nil {
		t.Fatal(err)
	}
	m := New(testDir(t))
	defer m.Close()
	dir := testDir(t)
	j, e := m.Submit(dir, Request{Model: id, Size: 512, Prompt: "draw a square"})
	if e != nil {
		t.Fatal(e)
	}
	success := waitStatus(t, m, dir, j.ID, "succeeded")
	if success.Model != id || success.Size != 512 {
		t.Fatal(success)
	}
	if _, e = m.Submit(dir, Request{Model: id, Size: 1024, Prompt: "draw a square"}); !errors.Is(e, ErrInvalid) {
		t.Fatal("unadvertised size accepted", e)
	}
}
