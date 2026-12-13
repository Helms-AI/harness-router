package ui

import (
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/media"
	"github.com/Helms-AI/harness-router/internal/router"
	"github.com/Helms-AI/harness-router/internal/telemetry"
)

//go:embed public
var assets embed.FS

const (
	cookieName      = "harness_router_ui"
	ticketLifetime  = time.Minute
	sessionLifetime = 8 * time.Hour
)

// A ticket and the session redeemed from it have one immutable workspace.
type session struct {
	Workspace string
	identity  os.FileInfo
	Expires   time.Time
	viewHash  [sha256.Size]byte
}

type credentials struct {
	mu       sync.Mutex
	tickets  map[[32]byte]session
	sessions map[[32]byte]session
}

func token(size int) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}
func prune(entries map[[32]byte]session, now time.Time) {
	for key, entry := range entries {
		if !entry.Expires.After(now) {
			delete(entries, key)
		}
	}
}
func (c *credentials) mint(workspace string) (string, error) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	prune(c.tickets, now)
	if len(c.tickets) >= 256 {
		return "", errors.New("too many pending UI tickets")
	}
	identity, err := os.Stat(workspace)
	if err != nil {
		return "", ErrInvalidWorkspace
	}
	t, err := token(32)
	if err == nil {
		c.tickets[sha256.Sum256([]byte(t))] = session{Workspace: workspace, identity: identity, Expires: now.Add(ticketLifetime)}
	}
	return t, err
}
func (c *credentials) exchange(ticket string) (cookie, view string, ok bool) {
	if len(ticket) != 64 {
		return "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	k := sha256.Sum256([]byte(ticket))
	entry, found := c.tickets[k]
	delete(c.tickets, k)
	if !found || !entry.Expires.After(now) {
		return "", "", false
	}
	prune(c.sessions, now)
	if len(c.sessions) >= 256 {
		return "", "", false
	}
	cookie, err := token(32)
	if err != nil {
		return "", "", false
	}
	view, err = token(16)
	if err != nil {
		return "", "", false
	}
	entry.Expires = now.Add(sessionLifetime)
	entry.viewHash = sha256.Sum256([]byte(view))
	c.sessions[sha256.Sum256([]byte(cookie))] = entry
	return cookie, view, true
}

// Cookies are shared across tabs and ports on a hostname. Use only a digest
// of the tab's independent selector in the name sent with those cookies.
func viewCookieName(digest [sha256.Size]byte) string {
	return cookieName + "_" + hex.EncodeToString(digest[:])
}

func (c *credentials) session(r *http.Request) (session, bool) {
	views := r.Header.Values("X-Harness-Router-View")
	if r.URL.Path == "/api/events/stream" {
		views = append(views, r.URL.Query()["view"]...)
	}
	if len(views) != 1 || len(views[0]) != 32 {
		return session{}, false
	}
	viewHash := sha256.Sum256([]byte(views[0]))
	cookie, err := r.Cookie(viewCookieName(viewHash))
	if err != nil || len(cookie.Value) != 64 {
		return session{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := sha256.Sum256([]byte(cookie.Value))
	entry, ok := c.sessions[key]
	if ok && !entry.Expires.After(time.Now()) {
		delete(c.sessions, key)
		ok = false
	}
	if !ok || entry.viewHash != viewHash {
		return session{}, false
	}
	return entry, true
}

type Server struct {
	engine     *router.Engine
	media      *media.Manager
	receiptKey []byte
	routing    *config.Store
	home       string
	devRoot    string
	store      *telemetry.Store
	timeoutMS  func() int
	auth       credentials
}

func New(store *telemetry.Store, timeoutMS func() int) *Server {
	return &Server{store: store, timeoutMS: timeoutMS, auth: credentials{tickets: make(map[[32]byte]session), sessions: make(map[[32]byte]session)}}
}

// WithRouting connects the dashboard editor to the live ingress configuration.
func (s *Server) WithRouting(store *config.Store, home string) *Server {
	s.routing, s.home = store, home
	return s
}

// WithExecution shares the daemon's model availability and its workspace-scoped image queue.
func (s *Server) WithExecution(engine *router.Engine, queue *media.Manager, token string) *Server {
	s.engine, s.media = engine, queue
	if token != "" {
		digest := sha256.Sum256([]byte("harness-router/job-receipt/v1\x00" + token))
		s.receiptKey = digest[:]
	}
	return s
}

// Handles identifies dashboard endpoints before the proxy's bearer-token check.
func Handles(p string) bool {
	switch p {
	case "/", "/index.html", "/app.js", "/style.css", "/routing.html", "/routing.js", "/routing.css", "/work-types.js", "/jobs.js", "/operations.js", "/job.html", "/_router/ui/exchange", "/_router/dev/revision":
		return true
	}
	return strings.HasPrefix(p, "/api/")
}

var ErrInvalidWorkspace = errors.New("cwd must be an existing absolute directory")

func (s *Server) MintTicket(cwd string) (string, error) {
	if !filepath.IsAbs(cwd) {
		return "", ErrInvalidWorkspace
	}
	canonical, err := filepath.EvalSymlinks(filepath.Clean(cwd))
	if err != nil {
		return "", ErrInvalidWorkspace
	}
	fi, err := os.Stat(canonical)
	if err != nil || !fi.IsDir() {
		return "", ErrInvalidWorkspace
	}
	return s.auth.mint(canonical)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data: blob:; font-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
	switch r.URL.Path {
	case "/", "/index.html", "/app.js", "/style.css", "/routing.html", "/routing.js", "/routing.css", "/work-types.js", "/jobs.js", "/operations.js", "/job.html":
		// This public login shell exchanges the fragment ticket before loading
		// any directory, backend name or decision. It contains no user data.
		if !method(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		file := strings.TrimPrefix(r.URL.Path, "/")
		if file == "" {
			file = "index.html"
		}
		b, err := s.asset(file)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		ct := map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8"}
		w.Header().Set("Content-Type", ct[path.Ext(file)])
		if r.Method != http.MethodHead {
			w.Write(b)
		}
	case "/_router/dev/revision":
		if s.devRoot == "" {
			http.NotFound(w, r)
			return
		}
		if !method(w, r, http.MethodGet) {
			return
		}
		if _, ok := s.auth.session(r); !ok {
			http.Error(w, "UI session required", 401)
			return
		}
		rev, err := s.revision()
		if err != nil {
			http.Error(w, "Could not read development assets", 503)
			return
		}
		writeJSON(w, map[string]string{"revision": rev})
	case "/_router/ui/exchange":
		if !method(w, r, http.MethodPost) {
			return
		}
		s.exchange(w, r)
	case "/api/routing", "/api/routing/preview":
		s.serveRouting(w, r)
	case "/api/work-types", "/api/work-types/try":
		s.serveWorkTypes(w, r)
	case "/api/operations":
		s.serveOperation(w, r)
	case "/api/decision-settings":
		s.serveDecisionSettings(w, r)
	case "/api/paths", "/api/metrics", "/api/events/stream":
		if !method(w, r, http.MethodGet) {
			return
		}
		session, ok := s.auth.session(r)
		if !ok {
			http.Error(w, "Open the dashboard with harness-router ui", http.StatusUnauthorized)
			return
		}
		f, err := telemetry.ParseFilter(r.URL.Query())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if f.Root != "" && f.Root != session.Workspace {
			http.Error(w, "Workspace is outside this view", http.StatusForbidden)
			return
		}
		f.Root, f.Exact = session.Workspace, true
		switch r.URL.Path {
		case "/api/paths":
			writeJSON(w, map[string]any{"workspace": session.Workspace, "paths": []telemetry.Path{{Cwd: session.Workspace}}})
		case "/api/metrics":
			s.metrics(w, r, f)
		case "/api/events/stream":
			s.stream(w, r, f, session.Expires)
		}

	default:
		if r.URL.Path == "/api/jobs" || strings.HasPrefix(r.URL.Path, "/api/jobs/") {
			s.serveJobs(w, r)
			return
		}
		http.NotFound(w, r)
	}
}
func (s *Server) metrics(w http.ResponseWriter, r *http.Request, f telemetry.Filter) {
	timeout := 1500
	if s.timeoutMS != nil {
		timeout = s.timeoutMS()
	}
	limit := 50
	if value := r.URL.Query().Get("limit"); value != "" {
		var err error
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 250 {
			apiError(w, 400, "Trace limit must be 1 to 250")
			return
		}
	}
	page, err := s.store.Page(r.Context(), f, r.URL.Query().Get("after"), limit)
	if err != nil {
		apiError(w, 400, "Could not read the requested trace page")
		return
	}
	summary, err := s.store.Summary(r.Context(), f)
	if err != nil {
		apiError(w, 503, "Could not read workspace statistics")
		return
	}
	writeJSON(w, map[string]any{"decision_timeout_ms": timeout, "summary": summary, "events": page.Events, "next": page.Next})

}
func method(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func (s *Server) exchange(w http.ResponseWriter, r *http.Request) {
	// Browsers send Origin on POST. Reject cross-origin redemption independent
	// of SameSite, including another service on the same localhost hostname.
	if len(r.Header.Values("Origin")) > 0 && !sameOrigin(r) {
		http.Error(w, "Origin denied", http.StatusForbidden)
		return
	}
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" {
		http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var req struct {
		Ticket string `json:"ticket"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		http.Error(w, "Invalid ticket request", http.StatusBadRequest)
		return
	}
	cookie, view, ok := s.auth.exchange(req.Ticket)
	if !ok {
		http.Error(w, "Ticket expired or unavailable", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: viewCookieName(sha256.Sum256([]byte(view))), Value: cookie, HttpOnly: true, Secure: r.TLS != nil, Path: "/", SameSite: http.SameSiteStrictMode, MaxAge: int(sessionLifetime.Seconds())})
	writeJSON(w, map[string]any{"ok": true, "view": view})
}
func (s *Server) stream(w http.ResponseWriter, r *http.Request, f telemetry.Filter, expires time.Time) {
	ch, unsubscribe := s.store.Subscribe(f)
	defer unsubscribe()
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	deadline := time.NewTimer(time.Until(expires))
	defer deadline.Stop()
	// Flush before waiting so clients can switch from initial loading to live.
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	if err := controller.Flush(); err != nil {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			return
		case <-heartbeat.C:
			controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
		case e, ok := <-ch:
			if !ok {
				return
			}
			if e.Cwd != f.Root {
				continue
			}
			e.RepoRoot = ""
			b, err := json.Marshal(e)
			if err != nil {
				return
			}
			controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err = fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
		}
		if err := controller.Flush(); err != nil {
			return
		}
		controller.SetWriteDeadline(time.Time{})
	}
}
