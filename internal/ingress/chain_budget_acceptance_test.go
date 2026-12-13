package ingress_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/telemetry"
)

const frameA = "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n"
const doneFrame = "data: [DONE]\n\n"

func sendBudgetStream(t *testing.T, front *httptest.Server) *http.Response {
	t.Helper()
	v := chat("check the stream")
	v["stream"] = true
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/chat/completions", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer test-bearer")
	r.Header.Set("Content-Type", "application/json")
	resp, err := front.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}
func silentStream(t *testing.T, hits *atomic.Int32, stopped chan<- bool) *httptest.Server {
	return upstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			stopped <- true
		case <-time.After(2 * time.Second):
			stopped <- false
		}
	})
}

func TestChainBudgetAdvancesBeforeFirstOutput(t *testing.T) {
	var silent, served atomic.Int32
	stopped := make(chan bool, 1)
	waiting := silentStream(t, &silent, stopped)
	good := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, frameA+doneFrame)
	})
	api, front := system(t, map[string]config.Model{"a": backend(waiting.URL, "chat"), "b": backend(good.URL, "chat")}, "a", "b")
	api.FirstOutputBudget = 400 * time.Millisecond
	start := time.Now()
	resp := sendBudgetStream(t, front)
	out, e := io.ReadAll(resp.Body)
	if e != nil || resp.StatusCode != 200 || string(out) != frameA+doneFrame || silent.Load() != 1 || served.Load() != 1 {
		t.Fatal(resp.StatusCode, string(out), e)
	}
	if time.Since(start) > 750*time.Millisecond {
		t.Fatal("fallback exceeded its first-output budget allowance")
	}
	select {
	case observed := <-stopped:
		if !observed {
			t.Fatal("upstream timed itself out")
		}
	case <-time.After(time.Second):
		t.Fatal("first candidate was not canceled")
	}
}

func TestFirstOutputDeadlineSharedAcrossThreeSilentStreams(t *testing.T) {
	var hits atomic.Int32
	stopped := make(chan bool, 3)
	var models = map[string]config.Model{}
	for _, id := range []string{"a", "b", "c"} {
		srv := silentStream(t, &hits, stopped)
		models[id] = backend(srv.URL, "chat")
	}
	api, front := system(t, models, "a", "b", "c")
	const budget = 360 * time.Millisecond
	api.FirstOutputBudget = budget
	events, unsub := api.Log.Subscribe(telemetry.Filter{})
	defer unsub()
	start := time.Now()
	resp := sendBudgetStream(t, front)
	body, e := io.ReadAll(resp.Body)
	elapsed := time.Since(start)
	if e != nil || resp.StatusCode != 502 || !strings.Contains(string(body), "before first byte") || hits.Load() != 3 {
		t.Fatal(resp.StatusCode, string(body), hits.Load(), e)
	}
	// Separate 360 ms budgets would take at least 1.08 seconds. Leave enough
	// scheduling headroom for the race detector without accepting that behavior.
	if elapsed < budget*2/3 || elapsed > budget*2 {
		t.Fatalf("three silent candidates consumed %v with %v budget", elapsed, budget)
	}
	for range 3 {
		select {
		case observed := <-stopped:
			if !observed {
				t.Fatal("candidate timed itself out")
			}
		case <-time.After(time.Second):
			t.Fatal("candidate context leaked")
		}
	}
	select {
	case event := <-events:
		if event.Failovers != 2 || len(event.Attempts) != 3 || event.Status != 502 {
			t.Fatal(event)
		}
	case <-time.After(time.Second):
		t.Fatal("missing failover trace")
	}
}

func TestActiveStreamOutlivesFirstOutputAndIdleDeadlines(t *testing.T) {
	// Keep the first connection alive until the test has observed its first
	// content frame. This distinguishes streaming delivery from buffering.
	received := make(chan struct{})
	var replay atomic.Int32
	active := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, frameA)
		w.(http.Flusher).Flush()
		select {
		case <-received:
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			return
		}
		for i := range 12 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(35 * time.Millisecond):
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"piece-%d\"}}]}\n\n", i)
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, doneFrame)
	})
	spare := upstream(t, func(w http.ResponseWriter, _ *http.Request) { replay.Add(1); w.WriteHeader(500) })
	api, front := system(t, map[string]config.Model{"a": backend(active.URL, "chat"), "b": backend(spare.URL, "chat")}, "a", "b")
	api.FirstOutputBudget = 180 * time.Millisecond
	api.StreamIdleTimeout = 200 * time.Millisecond
	resp := sendBudgetStream(t, front)
	r := bufio.NewReader(resp.Body)
	first, e := r.ReadString('\n')
	close(received)
	if e != nil || resp.StatusCode != 200 || !strings.Contains(first, "first") {
		t.Fatal(resp.StatusCode, first, e)
	}
	start := time.Now()
	rest, e := io.ReadAll(r)
	if e != nil || !strings.Contains(string(rest), "piece-11") || !strings.HasSuffix(string(rest), doneFrame) || replay.Load() != 0 || time.Since(start) < api.StreamIdleTimeout {
		t.Fatalf("active stream failed, %q %v", rest, e)
	}
}

func TestIdleAfterCommittedFrameAbortsWithoutReplaying(t *testing.T) {
	var replay atomic.Int32
	stopped := make(chan bool, 1)
	stall := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, frameA)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			stopped <- true
		case <-time.After(2 * time.Second):
			stopped <- false
		}
	})
	spare := upstream(t, func(w http.ResponseWriter, _ *http.Request) { replay.Add(1); io.WriteString(w, doneFrame) })
	api, front := system(t, map[string]config.Model{"a": backend(stall.URL, "chat"), "b": backend(spare.URL, "chat")}, "a", "b")
	api.FirstOutputBudget = 600 * time.Millisecond
	api.StreamIdleTimeout = 100 * time.Millisecond
	events, unsub := api.Log.Subscribe(telemetry.Filter{})
	defer unsub()
	start := time.Now()
	resp := sendBudgetStream(t, front)
	body, e := io.ReadAll(resp.Body)
	if e != nil || resp.StatusCode != 200 || string(body) != frameA || replay.Load() != 0 || time.Since(start) > time.Second {
		t.Fatal(resp.StatusCode, string(body), e, replay.Load())
	}
	select {
	case observed := <-stopped:
		if !observed {
			t.Fatal("missing idle cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("upstream leaked")
	}
	select {
	case event := <-events:
		if event.Status != 502 || event.Failovers != 0 || event.Backend != "a" {
			t.Fatal(event)
		}
	case <-time.After(time.Second):
		t.Fatal("missing interrupted trace")
	}
}
