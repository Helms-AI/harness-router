package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ingress"
	"github.com/Helms-AI/harness-router/internal/router"
	"github.com/Helms-AI/harness-router/internal/service"
)

// A prompt-submit hook treats command failures differently on each host. Emit
// the host's blocking JSON even for setup, transport or malformed-input errors.
func nativeCommand(args []string, in io.Reader, out io.Writer) error {
	result, err := nativeRequest(args, in)
	if err != nil {
		result = ingress.NativeResult{Action: router.Block, Text: err.Error()}
	}
	result.Version = 1
	if args[0] == "native-hook" {
		if result.Action == router.Provider {
			return json.NewEncoder(out).Encode(struct{}{})
		}
		return json.NewEncoder(out).Encode(map[string]string{"decision": "block", "reason": result.Text})
	}
	return json.NewEncoder(out).Encode(result)
}

func nativeRequest(args []string, in io.Reader) (ingress.NativeResult, error) {
	var result ingress.NativeResult
	var harness string
	switch {
	case len(args) == 3 && args[1] == "--harness" && args[2] != "":
		harness = args[2]
	case len(args) == 1 && args[0] == "native-turn":
	default:
		return result, errors.New("Expected a native-turn request or --harness <name>")
	}
	raw, err := io.ReadAll(io.LimitReader(in, (2<<20)+1))
	if err != nil || len(raw) > 2<<20 {
		return result, errors.New("Prompt event exceeds the native turn limit")
	}
	var event struct {
		Version        int               `json:"schema_version"`
		Harness        string            `json:"harness"`
		Cwd            string            `json:"cwd"`
		Prompt         string            `json:"prompt"`
		RequestID      string            `json:"request_id"`
		TurnID         string            `json:"turn_id"`
		SessionID      string            `json:"session_id"`
		HasAttachments bool              `json:"has_attachments"`
		Images         []json.RawMessage `json:"images"`
		Attachments    []json.RawMessage `json:"attachments"`
	}
	if json.Unmarshal(bytes.TrimSpace(raw), &event) != nil || (event.Version != 0 && event.Version != 1) {
		return result, errors.New("Invalid native turn; expected a version 1 prompt event")
	}
	if event.Harness != "" {
		if harness != "" && harness != event.Harness {
			return result, errors.New("Harness in the request disagrees with --harness")
		}
		harness = event.Harness
	}
	if harness == "" {
		return result, errors.New("A native turn requires a harness name")
	}
	if event.Cwd == "" {
		event.Cwd, err = os.Getwd()
		if err != nil {
			return result, errors.New("Could not determine the harness working directory")
		}
	}
	home := config.Home()
	if err = config.LoadEnv(home); err != nil {
		return result, errors.New("Could not load the router environment; run harness-router setup")
	}
	exe, err := os.Executable()
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	rt, err := service.Status(ctx, home)
	if err != nil {
		if err = checkReady(home); err != nil {
			return result, err
		}
		rt, err = service.Start(ctx, home, exe)
		if err != nil {
			return result, errors.New("Could not start the verified router; run harness-router setup")
		}
	}
	requestID := event.RequestID
	if requestID == "" && event.TurnID != "" {
		requestID = event.SessionID + "/" + event.TurnID
	}
	input := ingress.NativeTurn{Version: 1, RequestID: requestID, Harness: harness, Cwd: event.Cwd, Prompt: event.Prompt, HasAttachments: event.HasAttachments || len(event.Images) > 0 || len(event.Attachments) > 0}
	input.SessionID = event.SessionID
	if os.Getenv("HARNESS_ROUTER_MANAGED_SESSION") != "" {
		input.DispatchTicket = os.Getenv("HARNESS_ROUTER_DISPATCH")
		if input.DispatchTicket == "" {
			return result, errors.New("Managed parent authorization unavailable")
		}
	}
	err = ingress.Control(ctx, "http://127.0.0.1:"+strconv.Itoa(rt.Port), config.Token(), "/_router/native-turn", input, &result)
	if errors.Is(err, config.ErrSetupRequired) {
		return result, err
	}
	if err != nil {
		return result, fmt.Errorf("Native routing unavailable (%w). Run harness-router setup and start the matching router build", err)
	}
	if result.Version != 1 {
		return result, errors.New("Unsupported native decision response")
	}
	switch result.Action {
	case router.Provider:
	case router.Block, router.Local:
		if result.Text == "" {
			return result, errors.New("Missing text in native routing result")
		}
	default:
		return result, errors.New("Unknown native routing action")
	}
	return result, nil
}

func checkReady(home string) error {
	store, err := load(home)
	if err != nil {
		return errors.New("Router setup is required. Run harness-router setup to select and verify a decision model")
	}
	if !store.Load().SetupVerified() {
		return errors.New("Router setup is required. Run harness-router setup to select and verify a decision model")
	}
	return nil
}
