package ingress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

func TestResponseSnapshotsAreEncryptedBoundedAndExpiring(t *testing.T) {
	h := newHistory()
	defer h.close()
	r := &ir.Request{Protocol: "responses", Raw: ir.Object{"input": "synthetic-private-sample"}}
	write := func(out io.Writer) error {
		_, err := io.WriteString(out, `{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"sample metadata"}]}]}`)
		return err
	}
	store := func(id string, w func(io.Writer) error) error {
		return h.save(context.Background(), r, id, router.Decision{Private: true}, "local", config.Model{Model: "m"}, w)
	}
	if err := store("good", write); err != nil {
		t.Fatal(err)
	}
	k := historyKey{scopeOf(r), "good"}
	record, err := h.acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(io.NewSectionReader(record.file, 0, record.size))
	if err != nil {
		t.Fatal(err)
	}
	for _, clear := range []string{"synthetic-private-sample", "sample metadata", "output_text"} {
		if bytes.Contains(data, []byte(clear)) {
			t.Fatalf("raw %q in spool", clear)
		}
	}
	items, err := record.read()
	if err != nil || len(items) != 2 {
		t.Fatalf("authenticated replay failed: %v", err)
	}
	h.release(record)
	if err := store("too-large", func(out io.Writer) error {
		_, err := io.Copy(out, io.LimitReader(strings.NewReader(strings.Repeat("x", historyEntryLimit+1)), historyEntryLimit+1))
		return err
	}); err == nil {
		t.Fatal("oversize history retained")
	}
	if len(h.records) != 1 {
		t.Fatal("partial record visible")
	}
	h.mu.Lock()
	record.expires = time.Now().Add(-time.Minute)
	h.expireLocked(time.Now())
	h.mu.Unlock()
	if _, err = h.acquire(context.Background(), k); !errors.Is(err, errMissingHistory) {
		t.Fatal("expired response was accessible")
	}
	if _, err = record.file.Stat(); err == nil {
		t.Fatal("expired spool was not closed")
	}
}

func TestConcurrentResponseSnapshotsWaitForAWriter(t *testing.T) {
	h := newHistory()
	defer h.close()
	r := &ir.Request{Protocol: "responses", Raw: ir.Object{"input": "concurrent turn"}}
	save := func(ctx context.Context, id string, write func(io.Writer) error) error {
		return h.save(ctx, r, id, router.Decision{}, "local", config.Model{Model: "m"}, write)
	}
	output := func(w io.Writer) error {
		_, err := io.WriteString(w, `{"output":[]}`)
		return err
	}
	ready := make(chan struct{}, cap(h.writes))
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	completions := cap(h.writes) + 7
	results := make(chan error, completions)
	for i := 0; i < completions; i++ {
		id := fmt.Sprintf("resp_%d", i)
		if i < cap(h.writes) {
			go func() {
				results <- save(ctx, id, func(w io.Writer) error {
					ready <- struct{}{}
					<-release
					return output(w)
				})
			}()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal("history writer did not start")
			}
		} else {
			go func() { results <- save(ctx, id, output) }()
		}
	}
	// A full set of writers must wait until either a slot opens or the caller
	// cancels. The canceled response never becomes a visible snapshot.
	short, cancelShort := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelShort()
	if err := save(short, "canceled", output); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("saturated admission ignored the caller deadline: %v", err)
	}
	close(release)
	for range completions {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for i := range completions {
		key := historyKey{scopeOf(r), fmt.Sprintf("resp_%d", i)}
		rec, err := h.acquire(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		h.release(rec)
	}
}
