package ui

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"gopkg.in/yaml.v3"
)

func TestDashboardVerifiesAndSwitchesDecisionSettings(t *testing.T) {
	s, _, host, client := testDashboard(t)
	home := t.TempDir()
	store := new(config.Store)
	c := config.Defaults()
	c.Rules = []config.Rule{{Name: "Local summary", Enabled: true, Keywords: []string{"summarize"}, Target: "default"}}
	raw, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(home); err != nil {
		t.Fatal(err)
	}
	s.WithRouting(store, home)
	view := login(t, s, host, client, t.TempDir())
	const path = "/api/decision-settings"
	readView(t, client, host.URL+path, "", 401)
	readView(t, client, host.URL+path+"?scope=workspace", view, 400)
	read := func() config.DecisionPolicySnapshot {
		t.Helper()
		var snapshot config.DecisionPolicySnapshot
		if err := json.Unmarshal(readView(t, client, host.URL+path, view, 200), &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	before := read()
	var hits atomic.Int32
	const goodKey = "fixture-upstream-key"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var probe struct{ State struct{ Request string } }
		if r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer "+goodKey || json.NewDecoder(r.Body).Decode(&probe) != nil {
			http.Error(w, "denied", 401)
			return
		}
		p := .01
		if strings.Contains(probe.State.Request, "word apricot") {
			p = .99
		}
		writeJSON(w, map[string]any{"answers": map[string]any{"confirm_local_rule": map[string]any{"type": "noul", "noul": p}}})
	}))
	defer up.Close()
	first := dashboardDecisionModel{Provider: "systemone", Model: "fixture", URL: up.URL, APIKey: goodKey, ID: "evaluation"}
	min, timeout := .75, 2200
	submission := decisionSubmission{Revision: before.Revision, Models: []dashboardDecisionModel{first}, Confidence: &min, TimeoutMS: &timeout}
	put := func(v any, origin string, want int) []byte {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		r, err := http.NewRequest(http.MethodPut, host.URL+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Harness-Router-View", view)
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || bytes.Contains(body, []byte(goodKey)) || bytes.Contains(body, []byte(up.URL)) || bytes.Contains(body, []byte("router-secret:")) {
			t.Fatalf("decision settings response: status=%d want=%d, body=%s, error=%v", resp.StatusCode, want, body, err)
		}
		return body
	}
	put(submission, "https://unrelated.example", 403)
	put(map[string]any{"key_env": "UNRELATED", "revision": before.Revision}, host.URL, 400)
	if hits.Load() != 0 || store.Load().SetupVerified() {
		t.Fatal("an invalid settings request performed setup")
	}
	put(submission, host.URL, 200)
	current := store.Load()
	if !current.SetupVerified() || hits.Load() != 2 || current.Confidence != min || current.DecisionTimeout != timeout || len(current.Rules) != 1 || current.Rules[0].Name != "Local summary" || len(current.Decision) != 1 || current.Decision[0] != first.ID {
		t.Fatal("the running store did not publish the verified policy")
	}
	put(submission, host.URL, 409)
	after := read()
	submission.Revision = after.Revision
	submission.Models = []dashboardDecisionModel{{Provider: "saved", ID: first.ID, APIKey: "rejected-rotation"}}
	if message := put(submission, host.URL, 422); !bytes.Contains(message, []byte("API key")) {
		t.Fatalf("failed credential rotation did not explain how to recover: %s", message)
	}
	if !store.Load().SetupVerified() || read().Revision != after.Revision {
		t.Fatal("a failed replacement changed the active policy")
	}
	submission.Models = []dashboardDecisionModel{{Provider: "saved", ID: first.ID}}
	put(submission, host.URL, 200)
	persisted, err := os.ReadFile(file)
	if err != nil || bytes.Contains(persisted, []byte(goodKey)) {
		t.Fatal("configuration persisted the plaintext credential")
	}
	if err := store.Reload(home); err != nil || !store.Load().SetupVerified() {
		t.Fatalf("saved key could not be resolved after reload: %v", err)
	}
}
