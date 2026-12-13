package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/service"
)

var completedModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./-]{0,127}$`)

// nativeComplete is a terminal notification. It never asks the host to resume
// a finished turn or starts a daemon just to deliver an observation.
func nativeComplete(ctx context.Context, home string, args []string, in io.Reader, out io.Writer) error {
	if len(args) > 0 && args[0] == "native-complete" {
		args = args[1:]
	}
	if len(args) != 2 || args[0] != "--harness" || (args[1] != "codex" && args[1] != "claude-code") {
		return errors.New("usage: native-complete --harness codex|claude-code")
	}
	n, ok := decodeNativeCompletion(args[1], in)
	if ok && os.Getenv("HARNESS_ROUTER_MANAGED_SESSION") == "" {
		// Managed drivers report their native completion directly.
		_ = deliverNativeCompletion(ctx, home, n)
	}
	return json.NewEncoder(out).Encode(struct{}{})
}

func decodeNativeCompletion(harness string, in io.Reader) (ingress.NativeCompletion, bool) {
	var n ingress.NativeCompletion
	// The native hook may include private final text, transcript paths, errors,
	// and tool arguments. Decode a fixed metadata projection and never read
	// transcript files or forward those bodies to the service.
	var event struct {
		Event     string   `json:"hook_event_name"`
		Cwd       string   `json:"cwd"`
		SessionID string   `json:"session_id"`
		TurnID    string   `json:"turn_id"`
		RequestID string   `json:"request_id"`
		AgentID   string   `json:"agent_id"`
		Model     string   `json:"model"`
		ElapsedMS *int64   `json:"turn_duration_ms"`
		CostUSD   *float64 `json:"turn_cost_usd"`
		Usage     *struct {
			Input  *int64 `json:"input_tokens"`
			Output *int64 `json:"output_tokens"`
		} `json:"turn_usage"`
	}
	limited := &io.LimitedReader{R: in, N: (2 << 20) + 1}
	dec := json.NewDecoder(limited)
	if dec.Decode(&event) != nil || dec.Decode(new(any)) != io.EOF || limited.N == 0 || event.AgentID != "" {
		return n, false
	}
	switch event.Event {
	case "Stop":
		n.Status = "completed"
	case "StopFailure":
		if harness != "claude-code" {
			return n, false
		}
		n.Status = "failed"
	case "Interrupt":
		if harness != "codex" {
			return n, false
		}
		n.Status = "interrupted"
	default:
		return n, false
	}
	validID := func(id string) bool {
		return len(id) <= 256 && !strings.ContainsAny(id, "\x00\r\n")
	}
	if !validID(event.SessionID) || !validID(event.TurnID) || !validID(event.RequestID) {
		return n, false
	}
	n.RequestID = event.RequestID
	if n.RequestID == "" && event.TurnID != "" {
		n.RequestID = event.SessionID + "/" + event.TurnID
	}
	if len(n.RequestID) > 256 || n.RequestID == "" && event.SessionID == "" {
		return n, false
	}
	if event.Cwd == "" {
		event.Cwd, _ = os.Getwd()
	}
	if !filepath.IsAbs(event.Cwd) {
		return n, false
	}
	n.Cwd, n.Harness, n.SessionID = event.Cwd, harness, event.SessionID
	if completedModel.MatchString(event.Model) {
		n.Model = event.Model
	}
	valid := func(p *int64) *int64 {
		if p != nil && *p >= 0 && *p <= 1<<48 {
			return p
		}
		return nil
	}
	n.ElapsedMS = valid(event.ElapsedMS)
	if event.Usage != nil {
		n.InputTokens = valid(event.Usage.Input)
		n.OutputTokens = valid(event.Usage.Output)
	}
	if v := event.CostUSD; v != nil && *v >= 0 && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
		n.CostUSD = v
	}
	return n, true
}
func deliverNativeCompletion(parent context.Context, home string, n ingress.NativeCompletion) error {
	ctx, cancel := context.WithTimeout(parent, 1200*time.Millisecond)
	defer cancel()
	if err := config.LoadEnv(home); err != nil {
		return err
	}
	rt, err := service.Status(ctx, home)
	if err != nil {
		return err
	}
	var result struct {
		Correlated bool `json:"correlated"`
	}
	return ingress.Control(ctx, "http://127.0.0.1:"+strconv.Itoa(rt.Port), config.Token(), "/_router/native-complete", n, &result)
}
