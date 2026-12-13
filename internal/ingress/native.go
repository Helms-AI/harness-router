package ingress

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/egress"
	"github.com/Helms-AI/harness-router/internal/ir"
	"github.com/Helms-AI/harness-router/internal/media"
	"github.com/Helms-AI/harness-router/internal/router"
)

type NativeTurn struct {
	Version        int    `json:"schema_version"`
	Harness        string `json:"harness"`
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	RequestID      string `json:"request_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	DispatchTicket string `json:"dispatch_ticket,omitempty"`
	HasAttachments bool   `json:"has_attachments,omitempty"`
}
type NativeResult struct {
	Version int    `json:"schema_version"`
	Action  string `json:"action"`
	Text    string `json:"text,omitempty"`
	TraceID string `json:"trace_id,omitempty"`
	JobID   string `json:"job_id,omitempty"`
	JobURL  string `json:"job_url,omitempty"`
}

// The native integration consumes a complete, nonstreaming chat reply. Reuse
// the gateway's execution path for locality checks, wire conversion and metrics.
type nativeResponse struct {
	bytes.Buffer
	headers http.Header
	status  int
}

func (w *nativeResponse) Header() http.Header    { return w.headers }
func (w *nativeResponse) WriteHeader(status int) { w.status = status }

var nativeHarness = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$`)

func (s *Server) nativeTurn(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var turn NativeTurn
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&turn) != nil || dec.Decode(new(any)) != io.EOF || turn.Version != 1 || !nativeHarness.MatchString(turn.Harness) || (strings.TrimSpace(turn.Prompt) == "" && !turn.HasAttachments) || len(turn.RequestID) > 256 {
		problem(w, 400, "Invalid native turn")
		return
	}
	workspace, err := canonical(turn.Cwd)
	if err != nil {
		problem(w, 400, "Invalid native working directory")
		return
	}
	c := s.Config.Load().ForWorkspace(workspace.Cwd)
	if !c.SetupVerified() {
		problem(w, http.StatusPreconditionFailed, "Run harness-router setup before routing")
		return
	}
	body, _ := json.Marshal(ir.Object{"model": "auto", "messages": []ir.Object{{"role": "user", "content": turn.Prompt}}})
	req, err := ir.Parse("chat", body, turn.Harness, workspace.Cwd, workspace.Repo)
	if err != nil {
		problem(w, 400, "Invalid prompt")
		return
	}
	// Prompt submission hooks have no complete image payload or tool loop.
	// Never execute only the text portion of an attached request.
	req.External = turn.HasAttachments
	if turn.DispatchTicket != "" {
		m, err := s.sessionManager()
		if err != nil || s.authorizeNative(r.Context(), workspace.Cwd, turn.Harness, turn.Prompt) != nil || !m.ConsumeDispatch(workspace.Cwd, turn.Harness, turn.Prompt, turn.DispatchTicket) {
			reply(w, 200, NativeResult{Version: 1, Action: router.Block, Text: "Managed turn authorization expired. Return to the parent session."})
			return
		}
		reply(w, 200, NativeResult{Version: 1, Action: router.Provider})
		return
	}
	if !turn.HasAttachments && s.handleNativeIntent(w, r, turn, req, c, workspace.Cwd) {
		return
	}
	if c.TierFirst() {
		reply(w, 200, NativeResult{Version: 1, Action: router.Provider})
		return
	}
	var d router.Decision
	if turn.HasAttachments {
		d = router.PreviewRules(c, req)
		d.Stage, d.Destination, d.Tier, d.Chain, d.Reason = "A", router.Provider, router.Provider, nil, "Attachments require the native harness"
		if d.Private {
			d.Destination, d.Tier, d.Reason = router.Block, "private", "Private attachments require a capable local integration"
		}
	} else {
		d = s.Engine.Route(r.Context(), c, req)
	}
	if d.Destination != router.Local {
		event := decisionEvent(req, d, started)
		result := NativeResult{Version: 1, Action: d.Destination}
		if d.Destination == router.Provider {
			event.ID = s.rememberHandoff(workspace.Cwd, turn, started)
			result.TraceID = event.ID
		}
		if d.Destination == router.Block {
			event.Status, event.PrivacyBlocked = http.StatusForbidden, true
			result.Text = d.Reason
		}
		s.Log.Record(event)
		reply(w, 200, result)
		return
	}
	if d.Capability == "image.generate" {
		s.queueImage(w, turn, req, d, started)
		return
	}
	response := &nativeResponse{headers: make(http.Header)}
	s.execute(response, r.Context(), req, c, d, nil, started)
	var data ir.Object
	if response.status != 200 || json.NewDecoder(&response.Buffer).Decode(&data) != nil {
		reply(w, 200, NativeResult{Version: 1, Action: router.Block, Text: "Local generation failed. The prompt stayed with the local route."})
		return
	}
	answer := egress.Decode("chat", data)
	if strings.TrimSpace(answer.Text) == "" || len(answer.Calls) > 0 {
		reply(w, 200, NativeResult{Version: 1, Action: router.Block, Text: "The local model did not return a standalone text answer."})
		return
	}
	reply(w, 200, NativeResult{Version: 1, Action: router.Local, Text: answer.Text})
}

func (s *Server) queueImage(w http.ResponseWriter, turn NativeTurn, req *ir.Request, d router.Decision, started time.Time) {
	event := decisionEvent(req, d, started)
	event.Backend = d.SelectedCandidate
	if turn.RequestID == "" {
		turn.RequestID = config.Random()
	}
	key := sha256.Sum256([]byte(turn.Harness + "\x00" + turn.RequestID))
	job, err := s.Media.Submit(req.Cwd, media.Request{
		Prompt: turn.Prompt, Size: d.ImageSize, Seed: int64(binary.BigEndian.Uint32(key[:4])), IdempotencyKey: hex.EncodeToString(key[:]),
		WorkType: d.WorkType, Model: d.SelectedCandidate, Candidates: d.Chain, Harness: turn.Harness, Reason: d.MetadataReason(),
	})
	if err != nil {
		event.Status = http.StatusServiceUnavailable
		reason := "The local image worker could not accept the request."
		switch {
		case errors.Is(err, media.ErrQueueFull):
			reason = "The local image queue is full. Try again after a job finishes."
		case errors.Is(err, media.ErrConflict):
			event.Status = 409
			reason = "This request ID belongs to a different image submission."
		case errors.Is(err, media.ErrInvalid):
			event.Status = 400
			reason = "The local image worker cannot accept these image settings."
		}
		s.Log.Record(event)
		reply(w, 200, NativeResult{Version: 1, Action: router.Block, Text: reason})
		return
	}
	event.Status = http.StatusAccepted
	event.JobID = job.ID
	s.Log.Record(event)
	link := s.UI.JobLink(s.DashboardURL, req.Cwd, job.ID)
	msg := fmt.Sprintf("Local image job %s (%s). Open the job to see its progress and PNG.", job.ID, job.Status)
	if link != "" {
		msg += "\n" + link
	}
	reply(w, 200, NativeResult{Version: 1, Action: router.Local, Text: msg, JobID: job.ID, JobURL: link})
}
