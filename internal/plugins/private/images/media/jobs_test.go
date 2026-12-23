//go:build darwin || linux

package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testDir(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mockManager(t *testing.T, run func(context.Context, Request, io.Writer) error) *Manager {
	t.Helper()
	m := New(testDir(t))
	m.check = func(string) bool { return true }
	m.run = run
	t.Cleanup(m.Close)
	return m
}

func renderTestImage(ctx context.Context, r Request, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return png.Encode(w, image.NewGray(image.Rect(0, 0, r.Size, r.Size)))
}

func waitStatus(t *testing.T, m *Manager, workspace, id, want string) Job {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	var last Job
	for time.Now().Before(deadline) {
		var err error
		last, err = m.Get(workspace, id)
		if err != nil {
			t.Fatal(err)
		}
		if last.Status == want {
			return last
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("want %s, last %+v", want, last)
	return Job{}
}

func TestWorkspacePrivacyAndRetry(t *testing.T) {
	a, b := testDir(t), testDir(t)
	var runs atomic.Int32
	m := mockManager(t, func(ctx context.Context, r Request, w io.Writer) error {
		if runs.Add(1) == 1 {
			return errors.New("sensitive exception: " + r.Prompt)
		}
		return renderTestImage(ctx, r, w)
	})
	req := Request{Prompt: "private prompt A", IdempotencyKey: "stable", Size: 1024, Seed: 47}
	j, err := m.Submit(a, req)
	if err != nil {
		t.Fatal(err)
	}
	failed := waitStatus(t, m, a, j.ID, "failed")
	if strings.Contains(failed.Error, "sensitive") || strings.Contains(failed.Error, "prompt A") {
		t.Fatal("worker diagnostics leaked")
	}
	for i := 0; i < 2; i++ {
		dupe, err := m.Submit(a, req)
		if err != nil || dupe.ID != j.ID || dupe.Status != "failed" {
			t.Fatal(dupe, err)
		}
	}
	if runs.Load() != 1 {
		t.Fatal("implicitly retried")
	}
	req.Retry = true
	if _, err = m.Submit(a, req); err != nil {
		t.Fatal(err)
	}
	ok := waitStatus(t, m, a, j.ID, "succeeded")
	if ok.Artifact != artifactName(ok.ID) {
		t.Fatal(ok)
	}
	df, err := m.OpenArtifact(a, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := png.DecodeConfig(df); err != nil || cfg.Width != 1024 {
		t.Fatal(cfg, err)
	}
	df.Close()
	if _, err = m.Submit(a, req); err != nil || runs.Load() != 2 {
		t.Fatal("retried successful generation", err)
	}
	different := req
	different.Prompt = "other"
	if _, err = m.Submit(a, different); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err = m.Get(b, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = m.OpenArtifact(b, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if rows, err := m.List(b); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := m.List(a); err != nil || len(rows) != 1 || rows[0].ID != j.ID {
		t.Fatal(rows, err)
	}
	record, err := os.ReadFile(filepath.Join(m.recordDir(a), j.ID+".json"))
	if err != nil || bytes.Contains(record, []byte(req.Prompt)) || bytes.Contains(record, []byte(req.IdempotencyKey)) {
		t.Fatal("persisted plaintext prompt or key", err)
	}
	second, err := m.Submit(b, req)
	if err != nil || second.ID == j.ID {
		t.Fatal(second, err)
	}
	waitStatus(t, m, b, second.ID, "succeeded")
	m.Close()
	after := New(m.home)
	defer after.Close()
	old, err := after.Submit(a, req)
	if err != nil || old.Status != "succeeded" {
		t.Fatal("completed jobs must survive restart", old, err)
	}
}

func TestBoundedConcurrentRetryAndSingleton(t *testing.T) {
	workspace := testDir(t)
	start, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var active, max atomic.Int32
	m := mockManager(t, func(ctx context.Context, r Request, w io.Writer) error {
		once.Do(func() { close(start) })
		n := active.Add(1)
		if n > max.Load() {
			max.Store(n)
		}
		defer active.Add(-1)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-finish:
		}
		return renderTestImage(ctx, r, w)
	})
	var wg sync.WaitGroup
	ids := make(chan string, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, err := m.Submit(workspace, Request{Prompt: "A", IdempotencyKey: "same"})
			if err != nil {
				t.Error(err)
				return
			}
			ids <- j.ID
		}()
	}
	wg.Wait()
	close(ids)
	var id string
	for got := range ids {
		if id != "" && id != got {
			t.Fatal("duplicate id")
		}
		id = got
	}
	<-start
	other := New(m.home)
	other.check = func(string) bool { return true }
	defer other.Close()
	if j, err := other.Get(workspace, id); err != nil || j.Status != "running" {
		t.Fatal("reader treated active job as interrupted", j, err)
	}
	if _, err := other.Submit(workspace, Request{Prompt: "B"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("concurrent writer: %v", err)
	}
	for i := 1; i < maxOutstanding; i++ {
		if _, err := m.Submit(workspace, Request{Prompt: "B"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Submit(workspace, Request{Prompt: "excess"}); !errors.Is(err, ErrQueueFull) {
		t.Fatal(err)
	}
	close(finish)
	m.wg.Wait()
	if max.Load() != 1 {
		t.Fatal("multiple GPU workers", max.Load())
	}
}

func TestArtifactSymlinksTamperingAndMovedWorkspace(t *testing.T) {
	parent, foreign := testDir(t), testDir(t)
	workspace := filepath.Join(parent, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(workspace, link); err != nil {
		t.Fatal(err)
	}
	m := mockManager(t, renderTestImage)
	if _, err := m.Submit(link, Request{Prompt: "link"}); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted symlink", err)
	}
	first, err := m.Submit(workspace, Request{Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, workspace, first.ID, "succeeded")
	p := filepath.Join(workspace, artifactName(first.ID))
	hidden := filepath.Join(foreign, "secret")
	if err = os.WriteFile(hidden, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(hidden, p); err != nil {
		t.Fatal(err)
	}
	if _, err = m.OpenArtifact(workspace, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("served symlink", err)
	}
	if err = os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(hidden, p); err != nil {
		t.Fatal(err)
	}
	if _, err = m.OpenArtifact(workspace, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("served hardlink", err)
	}
	if err = os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.OpenArtifact(workspace, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("served modified artifact", err)
	}
	key := "collision"
	id, _ := jobID(workspace, key)
	if err = os.Symlink(hidden, filepath.Join(workspace, artifactName(id))); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Submit(workspace, Request{Prompt: "collision", IdempotencyKey: key}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, workspace, id, "failed")
	data, err := os.ReadFile(hidden)
	if err != nil || string(data) != "outside" {
		t.Fatal("wrote through symlink")
	}
	if _, err = m.Get(workspace, "../evil"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	start, done := make(chan struct{}), make(chan struct{})
	moved := mockManager(t, func(ctx context.Context, r Request, w io.Writer) error {
		close(start)
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		return renderTestImage(ctx, r, w)
	})
	r, err := moved.Submit(workspace, Request{Prompt: "while moving"})
	if err != nil {
		t.Fatal(err)
	}
	<-start
	old := filepath.Join(parent, "old")
	if err = os.Rename(workspace, old); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	close(done)
	waitStatus(t, moved, workspace, r.ID, "failed")
	for _, dir := range []string{old, workspace, foreign} {
		if _, err = os.Stat(filepath.Join(dir, artifactName(r.ID))); !os.IsNotExist(err) {
			t.Fatal("published after workspace replacement", dir, err)
		}
	}
}

func TestDeadlineShutdownAndInterruptedRecovery(t *testing.T) {
	dir := testDir(t)
	req := Request{Prompt: "recover", IdempotencyKey: "key"}
	m := mockManager(t, func(ctx context.Context, _ Request, _ io.Writer) error { <-ctx.Done(); return ctx.Err() })
	m.timeout = 15 * time.Millisecond
	first, err := m.Submit(dir, req)
	if err != nil {
		t.Fatal(err)
	}
	if j := waitStatus(t, m, dir, first.ID, "failed"); !strings.Contains(j.Error, "timed out") {
		t.Fatal(j)
	}
	// read and write expect m.mu held, as every Manager caller holds it: the
	// worker may still be releasing its lock after the job failed.
	m.mu.Lock()
	r, err := m.read(dir, first.ID)
	if err == nil {
		r.Status = "running"
		r.Error = ""
		err = m.write(dir, r)
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	restarted := New(m.home)
	restarted.check = func(string) bool { return true }
	restarted.run = renderTestImage
	defer restarted.Close()
	if j, err := restarted.Get(dir, first.ID); err != nil || j.Status != "failed" || !strings.Contains(j.Error, "interrupted") {
		t.Fatal(j, err)
	}
	req.Retry = true
	if j, err := restarted.Submit(dir, req); err != nil || j.ID != first.ID {
		t.Fatal(j, err)
	}
	waitStatus(t, restarted, dir, first.ID, "succeeded")
	restarted.mu.Lock()
	r, err = restarted.read(dir, first.ID)
	if err == nil {
		r.Status = "running"
		r.Artifact = ""
		err = restarted.write(dir, r)
	}
	restarted.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if j, err := restarted.Get(dir, first.ID); err != nil || j.Status != "succeeded" || j.Artifact != artifactName(j.ID) {
		t.Fatal("did not reconcile committed image", j, err)
	}
	restarted.Close()
	if _, err = restarted.Submit(dir, req); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestUnavailableInvalidAndUntrustedRecords(t *testing.T) {
	workspace, home := testDir(t), testDir(t)
	m := New(home)
	defer m.Close()
	if m.Ready() {
		t.Fatal("fresh home reported a worker")
	}
	if _, err := m.Submit(workspace, Request{Prompt: "hello"}); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("created runtime files while unavailable", entries, err)
	}
	for _, req := range []Request{{Prompt: " "}, {Prompt: "missing size", Size: 1536}, {Prompt: "bad seed", Seed: -1},
		{Prompt: "wrong model", Model: "https://example.invalid"}, {Prompt: strings.Repeat("x", 12289)},
		{Prompt: "hello", Harness: "one\ntwo"}, {Prompt: "hello", Reason: strings.Repeat("x", 513)}} {
		if _, err := m.Submit(workspace, req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	m.check = func(string) bool { return true }
	m.run = renderTestImage
	if err := os.Mkdir(filepath.Join(home, "media"), 0700); err != nil {
		t.Fatal(err)
	}
	foreign := testDir(t)
	if err := os.Symlink(foreign, filepath.Join(home, "media", "jobs")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Submit(workspace, Request{Prompt: "blocked"}); !errors.Is(err, ErrUnavailable) {
		t.Fatal("accepted record-directory symlink", err)
	}
	if _, err := m.List(workspace); !errors.Is(err, ErrUnavailable) {
		t.Fatal("listed linked metadata", err)
	}
	if entries, err := os.ReadDir(foreign); err != nil || len(entries) != 0 {
		t.Fatal("wrote outside job store", entries, err)
	}
	var bounded limitedBuffer
	if _, err := bounded.Write(make([]byte, maxPNG+1)); !errors.Is(err, ErrInvalid) {
		t.Fatal("unbounded worker output")
	}
}
