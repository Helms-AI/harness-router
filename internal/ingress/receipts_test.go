package ingress

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/telemetry"
)

func postReceipt(t *testing.T, s *Server, n NativeCompletion) (int, bool) {
	t.Helper()
	body, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.nativeComplete(w, httptest.NewRequest(http.MethodPost, "/_router/native-complete", bytes.NewReader(body)))
	var reply struct {
		Correlated bool `json:"correlated"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	return w.Code, reply.Correlated
}

func receiptWorkspace(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestNativeReceiptsCorrelateAndDeduplicateInWorkspace(t *testing.T) {
	cwd, other := receiptWorkspace(t), receiptWorkspace(t)
	log, err := telemetry.Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	s := &Server{Log: log}
	now := time.Now().Add(-time.Second)
	turn := NativeTurn{Harness: "codex", RequestID: "session/turn", SessionID: "session"}
	id := s.rememberHandoff(cwd, turn, now)
	// The native response can reach the service before the decision writer flushes.
	n := NativeCompletion{Cwd: cwd, Harness: "codex", RequestID: turn.RequestID, SessionID: turn.SessionID, Status: "completed", Model: "native.model"}
	if code, ok := postReceipt(t, s, n); code != 200 || !ok {
		t.Fatal("missing in-flight handoff", code, ok)
	}
	events, unsubscribe := log.Subscribe(telemetry.Filter{Root: cwd, Exact: true})
	defer unsubscribe()
	if !log.Record(telemetry.Event{ID: id, Timestamp: now, Cwd: cwd, Harness: "codex", Tier: "provider", Destination: "provider"}) {
		t.Fatal("failed to queue handoff")
	}
	select {
	case <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("handoff did not flush")
	}
	restored := &Server{Log: log}
	mutated := n
	cost := 1.25
	mutated.CostUSD = &cost
	mutated.Status = "failed"
	if code, ok := postReceipt(t, restored, mutated); code != 200 || !ok {
		t.Fatal("lost retry after restart", code, ok)
	}
	ctx := context.Background()
	page, err := log.Page(ctx, telemetry.Filter{Root: cwd, Exact: true}, "", 4)
	if err != nil || len(page.Events) != 1 || page.Events[0].Native == nil {
		t.Fatal(page, err)
	}
	o := page.Events[0].Native
	if o.Status != "completed" || o.Model != "native.model" || o.ElapsedMS == nil || *o.ElapsedMS < 900 || o.ElapsedSource != "router_handoff_to_stop" || o.InputTokens != nil || o.OutputTokens != nil || o.CostUSD != nil {
		t.Fatal(o)
	}
	for _, change := range []func(*NativeCompletion){
		func(v *NativeCompletion) { v.Cwd = other }, func(v *NativeCompletion) { v.Harness = "claude-code" }, func(v *NativeCompletion) { v.RequestID = "unknown" },
	} {
		bad := n
		change(&bad)
		if code, ok := postReceipt(t, s, bad); code != 200 || ok {
			t.Fatal("unrelated receipt accepted", code, ok)
		}
	}
	foreign, err := log.Page(ctx, telemetry.Filter{Root: other, Exact: true}, "", 5)
	if err != nil || len(foreign.Events) != 0 {
		t.Fatal(foreign, err)
	}
	bad := n
	v := int64(-1)
	bad.OutputTokens = &v
	if code, _ := postReceipt(t, s, bad); code != 400 {
		t.Fatal("accepted invalid native measurement")
	}
}

func TestNativeSessionOnlyReceiptsRequireUnambiguousHandoff(t *testing.T) {
	cwd := receiptWorkspace(t)
	log, err := telemetry.Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	s := &Server{Log: log}
	req := NativeTurn{Harness: "claude-code", SessionID: "ordinary"}
	n := NativeCompletion{Cwd: cwd, Harness: req.Harness, SessionID: req.SessionID}
	if code, ok := postReceipt(t, s, n); code != 200 || ok {
		t.Fatal("accepted a session without a handoff")
	}
	s.rememberHandoff(cwd, req, time.Now())
	for range 2 {
		if code, ok := postReceipt(t, s, n); code != 200 || !ok {
			t.Fatal("lost session-only stop or its duplicate", code, ok)
		}
	}
	secondID := s.rememberHandoff(cwd, req, time.Now())
	zero := int64(0)
	n.ElapsedMS = &zero
	n.InputTokens = &zero
	if code, ok := postReceipt(t, s, n); code != 200 || !ok {
		t.Fatal("next native turn did not correlate", code, ok)
	}
	events, unsubscribe := log.Subscribe(telemetry.Filter{Root: cwd, Exact: true})
	defer unsubscribe()
	if !log.Record(telemetry.Event{ID: secondID, Timestamp: time.Now(), Cwd: cwd, Harness: req.Harness, Tier: "provider", Destination: "provider"}) {
		t.Fatal("failed to queue native turn")
	}
	select {
	case <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("native handoff did not flush")
	}
	p, err := log.Page(context.Background(), telemetry.Filter{Root: cwd, Exact: true}, "", 4)
	if err != nil || len(p.Events) != 1 || p.Events[0].Native == nil {
		t.Fatal(p, err)
	}
	o := p.Events[0].Native
	if o.ElapsedMS == nil || *o.ElapsedMS != 0 || o.ElapsedSource != "native" || o.InputTokens == nil || *o.InputTokens != 0 || o.OutputTokens != nil {
		t.Fatal(o)
	}
	req.SessionID = "overlap"
	n.SessionID = req.SessionID
	s.rememberHandoff(cwd, req, time.Now())
	s.rememberHandoff(cwd, req, time.Now())
	if code, ok := postReceipt(t, s, n); code != 200 || ok {
		t.Fatal("ambiguous session receipt accepted", code, ok)
	}
}
