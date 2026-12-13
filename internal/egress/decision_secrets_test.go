package egress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
)

func TestDecisionSecretNeverLeavesItsEndpoint(t *testing.T) {
	home := t.TempDir()
	var foreignCalls atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { foreignCalls.Add(1); w.WriteHeader(204) }))
	defer foreign.Close()
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Error("unexpected original request")
		}
		http.Redirect(w, r, foreign.URL+"/v1/systemone", http.StatusTemporaryRedirect)
	}))
	defer target.Close()
	secret, err := config.NewDecisionSecret(home, config.Model{URL: target.URL, Model: "model-A", Protocol: "systemone"}, "fixture-secret")
	if err != nil {
		t.Fatal(err)
	}
	client := NewForHome(home)
	client.HTTP.CheckRedirect = nil // Also protect injected clients with default redirect behavior.
	m := secret.Model()
	ctx := secret.WithContext(context.Background())
	resp, err := client.Post(ctx, m, "/v1/systemone", O{"model": "model-A"})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 307 || calls.Load() != 1 || foreignCalls.Load() != 0 {
		t.Fatal("followed credential-bearing redirect")
	}
	for _, tc := range []struct {
		m           config.Model
		path, model string
	}{
		{m, "/elsewhere", "model-A"}, {m, "/v1/systemone", "model-B"},
	} {
		if _, err := client.Post(ctx, tc.m, tc.path, O{"model": tc.model}); err == nil {
			t.Fatal("sent credential on a mismatched request")
		}
	}
	m.URL = foreign.URL
	if _, err := client.Post(ctx, m, "/v1/systemone", O{"model": "model-A"}); err == nil {
		t.Fatal("accepted relocated backend")
	}
	if calls.Load() != 1 || foreignCalls.Load() != 0 {
		t.Fatal("unexpected network traffic after failed binding check")
	}
	m = secret.Model()
	if err := secret.Persist(); err != nil {
		t.Fatal(err)
	}
	otherClient := NewForHome(t.TempDir())
	if _, err := otherClient.Post(context.Background(), m, "/v1/systemone", O{"model": "model-A"}); err == nil {
		t.Fatal("another router state directory used the stored key")
	}
}
