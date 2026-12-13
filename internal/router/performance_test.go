//go:build !race

package router

import (
	"context"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"sort"
	"strings"
	"testing"
	"time"
)

// Exercise the complete decision fast path, including request normalization.
// Race-instrumented binaries have a separate functional verification gate.
func TestMedianFastPathBudget(t *testing.T) {
	c := config.Defaults()
	e := New(nil)
	body := []byte(`{"model":"coding","messages":[{"role":"system","content":"You review code."},{"role":"user","content":"` + strings.Repeat(" review the implementation", 96) + `"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`)
	times := make([]time.Duration, 1001)
	for i := range times {
		start := time.Now()
		r, err := ir.Parse("chat", body, "codex", "/work/repo", "/work/repo")
		if err != nil {
			t.Fatal(err)
		}
		d := e.Route(context.Background(), c, r)
		times[i] = time.Since(start)
		if d.Stage != "A" || d.Destination != Provider || len(d.Chain) != 0 {
			t.Fatal(d)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	median := times[len(times)/2]
	t.Logf("Stage A + canonical IR median for %d bytes: %s", len(body), median)
	if median >= 500*time.Microsecond {
		t.Fatalf("fast path budget exceeded: %s", median)
	}
}
