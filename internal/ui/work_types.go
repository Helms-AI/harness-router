package ui

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/router"
)

type workTypeDraft struct {
	Revision  string            `json:"revision"`
	WorkTypes []config.WorkType `json:"work_types"`
}

func (s *Server) serveWorkTypes(w http.ResponseWriter, r *http.Request) {
	session, ok := s.auth.session(r)
	if !ok {
		apiError(w, 401, "Open the dashboard with harness-router ui")
		return
	}
	preview := r.URL.Path == "/api/work-types/try"
	if preview {
		if !method(w, r, http.MethodPost) {
			return
		}
	} else if !method(w, r, http.MethodGet, http.MethodPut, http.MethodDelete) {
		return
	}
	if r.Method != http.MethodGet && !sameOrigin(r) {
		apiError(w, 403, "Origin denied")
		return
	}
	if s.routing == nil || s.routing.Load() == nil {
		apiError(w, 503, "Routing configuration unavailable")
		return
	}
	scope := "global"
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) > 0 && (len(q) != 1 || len(q["scope"]) != 1) {
		apiError(w, 400, "Use one work type scope")
		return
	}
	if len(q) > 0 {
		scope = q.Get("scope")
	}
	key := ""
	switch scope {
	case "workspace":
		key = session.Workspace
	case "global":
	default:
		apiError(w, 400, "Choose global or workspace scope")
		return
	}
	respond := func(snapshot config.WorkTypeSnapshot, err error) {
		routingResult(w, struct {
			config.WorkTypeSnapshot
			Activation config.Activation `json:"activation"`
			Scope      string            `json:"scope"`
			Workspace  string            `json:"workspace"`
		}{snapshot, activeFor(s.routing, snapshot.Revision), scope, session.Workspace}, err)
	}
	if r.Method == http.MethodGet {
		respond(s.routing.WorkTypesFor(s.home, key, session.Workspace))
		return
	}
	if !s.routing.Load().SetupVerified() {
		apiError(w, 412, "Verify a decision model before changing work types")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		var req struct {
			Revision string `json:"revision"`
		}
		if key == "" {
			apiError(w, 400, "Only workspace overrides can be reset")
			return
		}
		if !readRoutingJSON(w, r, &req) || !validRevision(w, req.Revision) {
			return
		}
		respond(s.routing.ResetWorkTypesFor(s.home, key, req.Revision, session.Workspace))
	case http.MethodPut:
		var req workTypeDraft
		if !readRoutingJSON(w, r, &req) || !validRevision(w, req.Revision) {
			return
		}
		if req.WorkTypes == nil {
			apiError(w, 400, "Provide a work_types array")
			return
		}
		respond(s.routing.SaveWorkTypesFor(s.home, key, req.Revision, req.WorkTypes, session.Workspace))
	case http.MethodPost:
		var req struct {
			workTypeDraft
			Prompt  string `json:"prompt"`
			Harness string `json:"harness"`
		}
		if !readRoutingJSON(w, r, &req) || !validRevision(w, req.Revision) {
			return
		}
		if req.WorkTypes == nil || strings.TrimSpace(req.Prompt) == "" || len(req.Prompt) > 65536 || len(req.Harness) > 96 {
			apiError(w, 400, "Provide a draft and a sample prompt of at most 64 KiB")
			return
		}
		if s.engine == nil {
			apiError(w, 503, "Decision service unavailable")
			return
		}
		candidate, err := s.routing.PreviewWorkTypesFor(s.home, key, req.Revision, req.WorkTypes, session.Workspace)
		if err != nil {
			routingResult(w, nil, err)
			return
		}
		if candidate.TierFirst() {
			apiError(w, 400, "Work type prompt testing requires provider-first routing")
			return
		}
		if !candidate.SetupVerified() {
			apiError(w, 412, "Verify your decision model before trying a prompt")
			return
		}
		if req.Harness == "" {
			req.Harness = "dashboard"
		}
		body, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": req.Prompt}}})
		turn, err := ir.Parse("chat", body, req.Harness, session.Workspace, "")
		if err != nil {
			apiError(w, 400, "Invalid sample prompt")
			return
		}
		engine := router.New(s.engine.Client)
		engine.Available = s.engine.Available
		d := engine.Route(r.Context(), candidate, turn)
		writeJSON(w, map[string]any{"destination": d.Destination, "work_type": d.WorkType, "model": d.SelectedCandidate, "decision_model": d.DecisionBackend, "reason": d.Reason, "confidence": d.Confidence, "leading_scores": d.LeadingScores, "eligible_models": append([]string{}, d.EligibleModels...)})
	}
}
