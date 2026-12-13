package ui

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/telemetry"
)

func testDashboard(t *testing.T) (*Server, *telemetry.Store, *httptest.Server, *http.Client) {
	t.Helper()
	store, err := telemetry.Open(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	ui := New(store, func() int { return 1350 })
	host := httptest.NewServer(ui)
	t.Cleanup(host.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return ui, store, host, &http.Client{Jar: jar, Timeout: 5 * time.Second}
}

func exchange(t *testing.T, client *http.Client, host, ticket, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", host+"/_router/ui/exchange", strings.NewReader(`{"ticket":"`+ticket+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func responseView(t *testing.T, resp *http.Response) string {
	t.Helper()
	var result struct {
		OK   bool
		View string
	}
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || !result.OK || len(result.View) != 32 {
		t.Fatalf("invalid view: %v", err)
	}
	return result.View
}

func login(t *testing.T, s *Server, host *httptest.Server, client *http.Client, workspace string) string {
	t.Helper()
	ticket, err := s.MintTicket(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return responseView(t, exchange(t, client, host.URL, ticket, host.URL))
}

func readView(t *testing.T, client *http.Client, url, view string, code int) []byte {
	t.Helper()
	r, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if view != "" {
		r.Header.Set("X-Harness-Router-View", view)
	}
	res, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != code {
		t.Fatalf("%s: %d %s, %v", r.URL.Path, res.StatusCode, b, err)
	}
	return b
}

func currentWorkspace(t *testing.T, body []byte) string {
	t.Helper()
	var snapshot struct {
		Workspace string           `json:"workspace"`
		Paths     []telemetry.Path `json:"paths"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Paths) != 1 || snapshot.Paths[0].Cwd != snapshot.Workspace || snapshot.Paths[0].RepoRoot != "" {
		t.Fatalf("invalid workspace projection: %s", body)
	}
	return snapshot.Workspace
}

func TestUISessionRequiresSingleUseTicketAndView(t *testing.T) {
	s, _, host, client := testDashboard(t)
	for _, p := range []string{"/api/metrics", "/api/paths", "/api/events/stream", "/api/routing"} {
		readView(t, client, host.URL+p, "", 401)
	}
	workspace := t.TempDir()
	for _, invalid := range []string{"", ".", filepath.Join(workspace, "missing")} {
		if _, err := s.MintTicket(invalid); err == nil {
			t.Fatal("granted ticket without valid directory")
		}
	}
	ticket, err := s.MintTicket(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if resp := exchange(t, client, host.URL, ticket, "http://localhost:2"); resp.StatusCode != 403 {
		t.Fatal("cross-origin exchange succeeded")
	}
	resp := exchange(t, client, host.URL, ticket, host.URL)
	view := responseView(t, resp)
	if cookies := resp.Cookies(); len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Path != "/" || cookies[0].Value == ticket || cookies[0].Name != viewCookieName(sha256.Sum256([]byte(view))) {
		t.Fatal("unsafe session cookie")
	}
	if replay := exchange(t, client, host.URL, ticket, host.URL); replay.StatusCode != 401 {
		t.Fatal("ticket replay succeeded")
	}
	readView(t, client, host.URL+"/api/paths", "", 401)
	readView(t, &http.Client{}, host.URL+"/api/paths", view, 401)
	for _, q := range []string{"since=yesterday", "status=0", "exact=garbage"} {
		readView(t, client, host.URL+"/api/metrics?"+q, view, 400)
	}
}

func TestDashboardTabsKeepSeparateWorkspaceViews(t *testing.T) {
	s, _, host, client := testDashboard(t)
	a, b := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "linked-workspace")
	if err := os.Symlink(a, alias); err != nil {
		alias = a
	}
	viewA := login(t, s, host, client, alias)
	viewB := login(t, s, host, client, b)
	if viewA == viewB {
		t.Fatal("reused view ID")
	}
	for view, folder := range map[string]string{viewA: a, viewB: b} {
		scope, err := filepath.EvalSymlinks(folder)
		if err != nil {
			t.Fatal(err)
		}
		// The shared cookie jar contains both sessions, even with no history.
		if got := currentWorkspace(t, readView(t, client, host.URL+"/api/paths", view, 200)); got != scope {
			t.Fatalf("tab selected %q, want %q", got, scope)
		}
	}
	readView(t, client, host.URL+"/api/paths?view="+viewB, "", 401)
	readView(t, client, host.URL+"/api/events/stream?view="+viewB, viewA, 401)
	for _, p := range []string{"/api/metrics", "/api/paths", "/api/events/stream"} {
		readView(t, client, host.URL+p+"?root="+url.QueryEscape(b), viewA, 403)
	}
}

func TestCookieJarAloneCannotSelectWorkspaceSession(t *testing.T) {
	s, _, host, client := testDashboard(t)
	viewA := login(t, s, host, client, t.TempDir())
	viewB := login(t, s, host, client, t.TempDir())
	url, err := url.Parse(host.URL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := client.Jar.Cookies(url)
	if len(cookies) != 2 {
		t.Fatalf("expected 2 session cookies, got %d", len(cookies))
	}
	for _, cookie := range cookies {
		for _, view := range []string{viewA, viewB} {
			if strings.Contains(cookie.Name, view) || strings.Contains(cookie.Value, view) {
				t.Fatal("raw tab selector appears in cookie jar")
			}
		}
		// A service receiving these hostname cookies can read names and values.
		// Neither those values nor the old credential-derived selector grants
		// a workspace without the independently issued tab selector.
		prior := sha256.Sum256([]byte(cookie.Value))
		for _, candidate := range []string{strings.TrimPrefix(cookie.Name, cookieName+"_"), cookie.Value, cookie.Value[:32], hex.EncodeToString(prior[:16])} {
			readView(t, client, host.URL+"/api/paths", candidate, 401)
		}
	}
	// Renaming B's cookie to A's hashed name must not rebind B to A's selector.
	var fromB *http.Cookie
	for _, cookie := range cookies {
		if cookie.Name == viewCookieName(sha256.Sum256([]byte(viewB))) {
			fromB = cookie
		}
	}
	if fromB == nil {
		t.Fatal("missing B's session cookie")
	}
	request, err := http.NewRequest("GET", host.URL+"/api/paths", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: viewCookieName(sha256.Sum256([]byte(viewA))), Value: fromB.Value})
	request.Header.Set("X-Harness-Router-View", viewA)
	resp, err := host.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("swapped session status %s", resp.Status)
	}
}

func TestDirectoryFilterHistoricalMetricsAndLiveStream(t *testing.T) {
	s, store, host, client := testDashboard(t)
	dir := t.TempDir()
	folder, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	view := login(t, s, host, client, folder)
	if got := currentWorkspace(t, readView(t, client, host.URL+"/api/paths", view, 200)); got != folder {
		t.Fatal(got)
	}
	base := time.Now().UTC()
	params := url.Values{"root": {folder}, "exact": {"0"}, "harness": {"pi"}, "tier": {"coding"}, "stage": {"B"}, "status": {"200"}, "since": {base.Add(-time.Hour).Format(time.RFC3339Nano)}, "until": {base.Add(time.Hour).Format(time.RFC3339Nano)}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", host.URL+"/api/events/stream?view="+view+"&"+params.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(resp.Status)
	}
	event := func(id, cwd string) telemetry.Event {
		return telemetry.Event{ID: id, Timestamp: base, Cwd: cwd, RepoRoot: filepath.Dir(folder), Harness: "pi", Tier: "coding", Stage: "B", Status: 200, InputTokens: 500, CacheReadTokens: 200, OutputTokens: 50, DecisionMS: 21.3, Confidence: .9}
	}
	wrongStage := event("wrong-stage", folder)
	wrongStage.Stage = "A"
	old := event("old", folder)
	old.Timestamp = base.Add(-2 * time.Hour)
	for _, row := range []telemetry.Event{
		event("parent", filepath.Dir(folder)), event("first", folder), event("child", filepath.Join(folder, "child")), event("prefix", folder+"-other"), wrongStage, old, event("no-cwd", ""), event("last", folder),
	} {
		if !store.Record(row) {
			t.Fatal("failed to enqueue event")
		}
	}
	scanner := bufio.NewScanner(resp.Body)
	var live []string
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var e telemetry.Event
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		if e.Cwd != folder || e.RepoRoot != "" {
			t.Fatalf("leaked stream path: %+v", e)
		}
		live = append(live, e.ID)
		if e.ID == "last" {
			break
		}
	}
	if !slices.Equal(live, []string{"first", "last"}) {
		t.Fatalf("live IDs: %v, %v", live, scanner.Err())
	}
	for _, root := range []string{"", folder} {
		params.Set("root", root)
		body := readView(t, client, host.URL+"/api/metrics?"+params.Encode(), view, 200)
		var metrics struct {
			Events  []telemetry.Event
			Timeout int  `json:"decision_timeout_ms"`
			Dropped *int `json:"dropped"`
		}
		if err := json.Unmarshal(body, &metrics); err != nil {
			t.Fatal(err)
		}
		if metrics.Timeout != 1350 || metrics.Dropped != nil || len(metrics.Events) != 2 || metrics.Events[0].ID != "last" || metrics.Events[1].ID != "first" {
			t.Fatalf("unexpected metrics: %s", body)
		}
		for _, e := range metrics.Events {
			if e.Cwd != folder || e.RepoRoot != "" {
				t.Fatalf("leaked historical path: %+v", e)
			}
		}
	}
	if got := currentWorkspace(t, readView(t, client, host.URL+"/api/paths", view, 200)); got != folder {
		t.Fatal(got)
	}
}
