package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/router"
)

type dashboardDecisionModel struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Model    string `json:"model"`
	URL      string `json:"url"`
	APIKey   string `json:"api_key"`
}

type decisionSubmission struct {
	WorkTypeMargin *float64                 `json:"work_type_margin"`
	Revision       string                   `json:"revision"`
	Models         []dashboardDecisionModel `json:"decision_models"`
	Confidence     *float64                 `json:"min_confidence"`
	TimeoutMS      *int                     `json:"decision_timeout_ms"`
}

func (s *Server) serveDecisionSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.auth.session(r); !ok {
		apiError(w, 401, "Open the dashboard with harness-router ui")
		return
	}
	if !method(w, r, http.MethodGet, http.MethodPut) {
		return
	}
	if r.Method == http.MethodPut && !sameOrigin(r) {
		apiError(w, 403, "Origin denied")
		return
	}
	if r.URL.RawQuery != "" {
		apiError(w, 400, "Decision settings are global. Use this endpoint without a query.")
		return
	}
	if s.routing == nil || s.routing.Load() == nil {
		apiError(w, 503, "Decision configuration unavailable")
		return
	}
	if r.Method == http.MethodPut {
		var req decisionSubmission
		if !readRoutingJSON(w, r, &req) || !validRevision(w, req.Revision) {
			return
		}
		if err := s.applyDecisionSettings(r.Context(), req); err != nil {
			switch {
			case errors.Is(err, config.ErrRoutingConflict):
				apiError(w, 409, "Settings changed in another session. Reload before applying your draft.")
			case errors.Is(err, config.ErrInvalidRouting):
				apiError(w, 400, err.Error())
			case errors.Is(err, config.ErrDecisionVerification):
				apiError(w, 422, decisionVerificationMessage(err))
			default:
				apiError(w, 503, "Could not save the decision settings")
			}
			return
		}
	}
	view, err := s.routing.DecisionPolicyView(s.home)
	routingResult(w, struct {
		config.DecisionPolicySnapshot
		Activation config.Activation `json:"activation"`
	}{view, activeFor(s.routing, view.Revision)}, err)
}

// Only the submitted key can acquire a new binding. A saved credential is
// reused with the endpoint and model already registered by the operator.
func (s *Server) applyDecisionSettings(ctx context.Context, req decisionSubmission) error {
	if req.Confidence == nil || *req.Confidence < 0 || *req.Confidence > 1 ||
		req.TimeoutMS == nil || *req.TimeoutMS < 1 || *req.TimeoutMS > config.MaxDecisionTimeoutMS ||
		len(req.Models) == 0 || len(req.Models) > config.MaxDecisionModels {
		return fmt.Errorf("%w: choose 1–%d models, a confidence from 0 to 1 and a timeout from 1 to %d ms", config.ErrInvalidRouting, config.MaxDecisionModels, config.MaxDecisionTimeoutMS)
	}
	c := s.routing.Load()
	p := config.DecisionPolicy{WorkTypeMargin: req.WorkTypeMargin, MinConfidence: *req.Confidence, TimeoutMS: *req.TimeoutMS, Definitions: make(map[string]config.Model)}
	var secrets []*config.DecisionSecret
	for _, row := range req.Models {
		choice := config.DecisionChoice{Provider: row.Provider, ID: row.ID, Model: row.Model, URL: row.URL}
		id, model, err := choice.Resolve(c)
		if err != nil {
			return fmt.Errorf("%w: %v", config.ErrInvalidRouting, err)
		}
		p.Models = append(p.Models, id)
		if row.Provider == "saved" && row.APIKey == "" {
			continue
		}
		if row.Provider == "saved" {
			model = c.Models[id]
		}
		if row.APIKey != "" {
			secret, err := config.NewDecisionSecret(s.home, model, row.APIKey)
			if err != nil {
				return fmt.Errorf("%w: enter a valid bearer key for a remote System One model", config.ErrInvalidRouting)
			}
			secrets = append(secrets, secret)
			ctx = secret.WithContext(ctx)
			model = secret.Model()
		}
		p.Definitions[id] = model
	}
	cli := egress.NewForHome(s.home)
	defer cli.HTTP.CloseIdleConnections()
	var probeErr error
	verify := func(candidate *config.Config) error {
		probeErr = router.VerifyDecisionModels(ctx, candidate, cli)
		return probeErr
	}
	persist := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, secret := range secrets {
			if err := secret.Persist(); err != nil {
				return err
			}
		}
		return nil
	}
	err := s.routing.SaveDecisionPolicy(s.home, req.Revision, p, verify, persist)
	if errors.Is(err, config.ErrDecisionVerification) && probeErr != nil {
		return errors.Join(err, probeErr)
	}
	return err
}

// Transport and upstream errors may contain private addresses or response
// data. Return operator actions without forwarding raw diagnostics to a tab.
func decisionVerificationMessage(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "deadline exceeded"):
		return "Verification timed out. Check the endpoint or increase the decision timeout."
	case strings.Contains(msg, "credential"), strings.Contains(msg, "HTTP 401"), strings.Contains(msg, "HTTP 403"):
		return "Verification could not authenticate. Check the API key for the selected service."
	case strings.Contains(msg, "unavailable locally"):
		return "Local verification failed. Check the Ollama address and that the installed model supports decisions."
	case strings.Contains(msg, "distinguish"):
		return "The model did not confidently approve and decline the two verification tasks. Check the model and confidence threshold."
	default:
		return "Verification failed. Check that the selected model and endpoint are available and support the configured decision protocol."
	}
}
