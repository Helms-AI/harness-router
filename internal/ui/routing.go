package ui

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

const routingBodyLimit = 1 << 20

func sameOrigin(r *http.Request) bool {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	origins := r.Header.Values("Origin")
	return len(origins) == 1 && strings.EqualFold(origins[0], scheme+"://"+r.Host)
}

func apiError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func readRoutingJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		apiError(w, 415, "Expected application/json")
		return false
	}
	reader := http.MaxBytesReader(w, r.Body, routingBodyLimit)
	defer reader.Close()
	d := json.NewDecoder(reader)
	d.DisallowUnknownFields()
	err = d.Decode(value)
	if err == nil {
		err = d.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		apiError(w, 413, "Routing request exceeds the size limit")
	} else {
		apiError(w, 400, "Invalid routing request JSON")
	}
	return false
}

func routingResult(w http.ResponseWriter, result any, err error) {
	switch {
	case err == nil:
		writeJSON(w, result)
	case errors.Is(err, config.ErrSetupRequired):
		apiError(w, http.StatusPreconditionFailed, "Verify a decision model before changing routing settings")
	case errors.Is(err, config.ErrRoutingConflict):
		apiError(w, 409, err.Error())
	case errors.Is(err, config.ErrInvalidRouting):
		apiError(w, 400, err.Error())
	default:
		// YAML parse errors and file paths can contain private configuration.
		apiError(w, 503, "Could not access the routing configuration")
	}
}

func allowedSelectors(w http.ResponseWriter, cwd string, rules []config.Rule) bool {
	for _, r := range rules {
		if r.Workspace != "" && r.Workspace != "." && r.Workspace != "$cwd" && r.Workspace != cwd {
			apiError(w, 403, "Workspace selectors must use this dashboard's directory")
			return false
		}
	}
	return true
}

func validRevision(w http.ResponseWriter, value string) bool {
	if revision, err := hex.DecodeString(value); err != nil || len(revision) != 32 {
		apiError(w, 400, "A config revision from the editor is required")
		return false
	}
	return true
}

func (s *Server) serveRouting(w http.ResponseWriter, r *http.Request) {
	session, ok := s.auth.session(r)
	if !ok {
		apiError(w, 401, "Open the dashboard with harness-router ui")
		return
	}
	preview := r.URL.Path == "/api/routing/preview"
	if (preview && r.Method != http.MethodPost) || (!preview && r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete) {
		allow := "GET, PUT, DELETE"
		if preview {
			allow = "POST"
		}
		w.Header().Set("Allow", allow)
		apiError(w, 405, "Method not allowed")
		return
	}
	if r.Method != http.MethodGet && !sameOrigin(r) {
		apiError(w, 403, "Origin denied")
		return
	}
	if s.routing == nil {
		apiError(w, 503, "Routing configuration unavailable")
		return
	}
	if r.Method != http.MethodGet && !s.routing.Load().SetupVerified() {
		apiError(w, http.StatusPreconditionFailed, "Run harness-router setup before editing or previewing rules")
		return
	}
	scope := "global"
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || (len(query) != 0 && (len(query) != 1 || len(query["scope"]) != 1)) {
		apiError(w, 400, "Use a single routing scope")
		return
	}
	if len(query) != 0 {
		scope = query.Get("scope")
	}
	key := ""
	switch scope {
	case "global":
	case "workspace":
		key = session.Workspace
	default:
		apiError(w, 400, "Choose global or workspace routing")
		return
	}

	respond := func(snapshot config.RoutingSnapshot, err error) {
		routingResult(w, struct {
			config.RoutingSnapshot
			Activation config.Activation `json:"activation"`
			Scope      string            `json:"scope"`
			Workspace  string            `json:"workspace"`
		}{snapshot, activeFor(s.routing, snapshot.Revision), scope, session.Workspace}, err)
	}
	switch r.Method {
	case http.MethodGet:
		respond(s.routing.RoutingFor(s.home, key, session.Workspace))
	case http.MethodDelete:
		if key == "" {
			apiError(w, 400, "Only a workspace override can be reset")
			return
		}
		var req struct {
			Revision string `json:"revision"`
			ID       string `json:"id,omitempty"`
		}
		if !readRoutingJSON(w, r, &req) || !validRevision(w, req.Revision) {
			return
		}
		if req.ID != "" {
			respond(s.routing.ResetRoutingRule(s.home, scope, session.Workspace, req.Revision, req.ID))
			return
		}
		respond(s.routing.ResetRoutingFor(s.home, key, req.Revision, session.Workspace))
	case http.MethodPut:
		var req struct {
			Revision string `json:"revision"`
			config.RoutingSettings
		}
		if !readRoutingJSON(w, r, &req) || !validRevision(w, req.Revision) || !allowedSelectors(w, session.Workspace, req.Rules) {
			return
		}
		respond(s.routing.SaveRoutingFor(s.home, key, req.Revision, req.RoutingSettings, session.Workspace))
	case http.MethodPost:
		var req struct {
			config.RoutingSettings
			Prompt  string `json:"prompt"`
			Harness string `json:"harness"`
			Cwd     string `json:"cwd"`
		}
		if !readRoutingJSON(w, r, &req) {
			return
		}
		if req.Cwd != "" && req.Cwd != session.Workspace {
			apiError(w, 403, "Preview is limited to this dashboard's directory")
			return
		}
		if strings.TrimSpace(req.Prompt) == "" {
			apiError(w, 400, "Enter a prompt to preview")
			return
		}
		if len(req.Harness) > 96 {
			apiError(w, 400, "Harness ID must be at most 96 bytes")
			return
		}
		if !allowedSelectors(w, session.Workspace, req.Rules) {
			return
		}
		candidate, err := s.routing.PreviewRoutingFor(s.home, key, req.RoutingSettings, session.Workspace)
		if err != nil {
			routingResult(w, nil, err)
			return
		}
		if req.Harness == "" {
			req.Harness = "unknown"
		}
		raw, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": req.Prompt}}})
		turn, err := ir.Parse("chat", raw, req.Harness, session.Workspace, "")
		if err != nil {
			apiError(w, 400, "Invalid preview input")
			return
		}
		d := router.PreviewRules(candidate, turn)
		for _, r := range candidate.Rules {
			if r.Name == d.MatchedRule && r.Workspace != "" && config.CanonicalRuleWorkspace(r.Workspace) != session.Workspace {
				d.MatchedRule = ""
				break
			}
		}
		writeJSON(w, d)
	}
}

func activeFor(s *config.Store, saved string) config.Activation {
	active := s.Load()
	return config.ActivationFor(saved, active.Revision(), active.SetupVerified())
}
