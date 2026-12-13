package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Helms-AI/harness-router/internal/operation"
)

type limitedCLI struct{ bytes.Buffer }

func (l *limitedCLI) Write(b []byte) (int, error) {
	if len(b) > 4<<20-l.Len() {
		return 0, errors.New("native response exceeds limit")
	}
	return l.Buffer.Write(b)
}
func (s *Server) serveOperation(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	session, ok := s.auth.session(r)
	if !ok {
		apiError(w, 401, "Open this workspace dashboard")
		return
	}
	if !sameOrigin(r) || r.URL.RawQuery != "" {
		apiError(w, 403, "Workspace operation requires a same-origin request")
		return
	}
	var q operation.Call
	if !readRoutingJSON(w, r, &q) {
		return
	}
	if !operation.Known(q.Command, q.Action) {
		apiError(w, 400, "Unknown workspace operation")
		return
	}
	resolved, err := filepath.EvalSymlinks(session.Workspace)
	if err != nil || resolved != session.Workspace {
		apiError(w, 409, "Workspace changed. Reopen the dashboard.")
		return
	}
	current, err := os.Stat(resolved)
	if err != nil || session.identity == nil || !os.SameFile(current, session.identity) {
		apiError(w, 409, "Workspace changed. Reopen the dashboard.")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		apiError(w, 503, "CLI unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, q.Command, q.Action)
	cmd.Dir = resolved
	cmd.Stdin = bytes.NewReader(q.Arguments)
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 2 * time.Second
	var output limitedCLI
	cmd.Stdout = &output
	err = cmd.Run()
	if !json.Valid(output.Bytes()) {
		apiError(w, 503, "CLI operation unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
	}
	_, _ = w.Write(output.Bytes())
}
