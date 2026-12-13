package ui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Helms-AI/harness-router/internal/media"
)

func TestImageReceiptsAreIsolatedFromWorkspaceAndEditorSessions(t *testing.T) {
	s, _, host, client := testDashboard(t)
	home, workspace := t.TempDir(), t.TempDir()
	queue := media.New(home)
	defer queue.Close()
	s.WithExecution(nil, queue, "private-test-daemon-token")
	job := strings.Repeat("a", 32)
	link, err := url.Parse(s.JobLink(host.URL, workspace, job))
	if err != nil || link.Path != "/job.html" {
		t.Fatal("invalid receipt link", err)
	}
	hash, err := url.ParseQuery(link.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	receipt := hash.Get("receipt")
	if len(receipt) == 0 || strings.Contains(link.String(), workspace) || s.receiptWorkspace(receipt, job) != workspace {
		t.Fatal("receipt did not bind to the originating workspace")
	}
	get := func(path, credential string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Harness-Router-Receipt", credential)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d", path, w.Code, want)
		}
	}
	get("/api/jobs/"+job, receipt, 404) // valid receipt, nonexistent job
	get("/api/jobs/"+strings.Repeat("b", 32), receipt, 401)
	get("/api/jobs", receipt, 401)
	get("/api/work-types", receipt, 401)
	get("/api/decision-settings", receipt, 401)
	get("/api/jobs/"+job, "bogus"+receipt, 401)
	s.WithExecution(nil, queue, "rotated-test-daemon-token")
	get("/api/jobs/"+job, receipt, 401)
	view := login(t, s, host, client, workspace)
	readView(t, client, host.URL+"/api/jobs", view, 200)
	readView(t, client, host.URL+"/api/jobs?cwd=/other", view, 400)
}
