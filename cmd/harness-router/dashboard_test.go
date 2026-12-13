package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
)

func TestFirstDashboardOpensBeforeRoutingIsEnabled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_ROUTER_TOKEN", "")
	if err := os.Unsetenv("HARNESS_ROUTER_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if err := config.PrepareDashboard(home, func() error { return ensureRouterToken(home) }); err != nil {
		t.Fatal(err)
	}
	store, err := load(home)
	if err != nil {
		t.Fatal(err)
	}
	if checkReady(home) == nil || store.Load().SetupVerified() || len(store.Load().Models) != 0 || config.Token() == "" {
		t.Fatal("first launch must authenticate the dashboard and keep the router locked")
	}
	if _, err := os.Stat(filepath.Join(home, config.SetupFile)); !os.IsNotExist(err) {
		t.Fatal("first launch wrote a verification receipt")
	}
	server := ingress.New(store, home, config.Token(), nil)
	defer server.Close()
	host := httptest.NewServer(server)
	defer host.Close()
	link, err := dashboardLink(context.Background(), host.URL, host.URL, config.Token())
	if err != nil || !strings.HasPrefix(link, host.URL+"/routing.html#ticket=") {
		t.Fatalf("first launch did not open authenticated setup: %v", err)
	}
}

func TestDashboardTicketUsesCallerDirectoryAndRequiresScope(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ticket := strings.Repeat("a", 64)
	for _, c := range []struct {
		scoped, setupRequired bool
		page                  string
	}{
		{false, false, ""}, {true, false, "/"}, {true, true, "/routing.html"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Cwd string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Cwd != cwd || r.URL.Path != "/_router/ui/ticket" || r.Header.Get("Authorization") != "Bearer local-test" {
				t.Errorf("invalid scope request: %+v, %v", body, err)
			}
			json.NewEncoder(w).Encode(map[string]any{"ticket": ticket, "scoped": c.scoped, "setup_required": c.setupRequired})
		}))
		got, err := dashboardLink(context.Background(), srv.URL, srv.URL, "local-test")
		srv.Close()
		if c.scoped && (err != nil || got != srv.URL+c.page+"#ticket="+ticket) || !c.scoped && (err == nil || got != "") {
			t.Fatalf("scope=%v: %q, %v", c.scoped, got, err)
		}
	}
}
