package ui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"gopkg.in/yaml.v3"
)

func TestDashboardRulesAndReferencesMatchExactCLIView(t *testing.T) {
	s, _, host, client := testDashboard(t)
	a, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	c := config.Defaults()
	c.RoutingMode = "tier_first"
	c.WorkTypes = []config.WorkType{{ID: "draft", Name: "Draft", Description: "Rewrite a phrase.", Enabled: true, Capability: config.TextGeneration, Candidates: []config.WorkCandidate{{Model: c.Decision[0]}}}}
	c.Rules = []config.Rule{{Name: "Global rewrite", Enabled: true, Harness: "codex", Target: "draft"}, {Name: "Foreign rule", Enabled: true, Workspace: b, Target: "draft"}, {Name: "Local rule", Enabled: true, Workspace: a, Target: "draft"}}
	data, _ := yaml.Marshal(c)
	if err = os.WriteFile(filepath.Join(home, "config.yaml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = config.CompleteSetup(home, "", config.Model{}, func(*config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	store := new(config.Store)
	if err = store.Reload(home); err != nil {
		t.Fatal(err)
	}
	s.WithRouting(store, home)
	viewer := login(t, s, host, client, a)
	for _, scope := range []string{"global", "workspace"} {
		cli, err := store.RulesView(home, scope, a)
		if err != nil {
			t.Fatal(err)
		}
		raw := readView(t, client, host.URL+"/api/routing?scope="+scope, viewer, 200)
		var route config.RoutingSnapshot
		if err = json.Unmarshal(raw, &route); err != nil {
			t.Fatal(err)
		}
		expected, _ := json.Marshal(cli.Rules)
		seen, _ := json.Marshal(route.Rules)
		if !bytes.Equal(expected, seen) || bytes.Contains(raw, []byte(b)) || bytes.Contains(raw, []byte("Foreign rule")) {
			t.Fatal("foreign rule exposed", string(raw))
		}
		work := readView(t, client, host.URL+"/api/work-types?scope="+scope, viewer, 200)
		if bytes.Contains(work, []byte("Foreign rule")) || !bytes.Contains(work, []byte("Local rule")) {
			t.Fatal("foreign reference exposed", string(work))
		}
	}
}
func TestJobReceiptCannotCancelOrRetry(t *testing.T) {
	s, _, host, _ := testDashboard(t)
	s.WithExecution(nil, nil, "test-token")
	id := strings.Repeat("a", 32)
	link := s.JobLink(host.URL, t.TempDir(), id)
	_, token, ok := strings.Cut(link, "&receipt=")
	if !ok {
		t.Fatal("missing token")
	}
	for _, action := range []string{"cancel", "retry"} {
		r := httptest.NewRequest(http.MethodPost, "/api/jobs/"+id+"/"+action, strings.NewReader("{}"))
		r.Header.Set("Origin", host.URL)
		r.Header.Set("X-Harness-Router-Receipt", token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatal(action, w.Code)
		}
	}
}
