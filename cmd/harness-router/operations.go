package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Helms-AI/harness-router/internal/harnesses"
	"github.com/Helms-AI/harness-router/internal/operation"
	"github.com/Helms-AI/harness-router/internal/ops"
	"github.com/Helms-AI/harness-router/internal/service"
)

func terminalInput(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	s, e := f.Stat()
	return e == nil && s.Mode()&os.ModeCharDevice != 0
}
func limitedInput(in io.Reader) ([]byte, error) {
	b, e := io.ReadAll(io.LimitReader(in, (1<<20)+1))
	if len(b) > 1<<20 {
		return nil, errors.New("command input exceeds 1 MiB")
	}
	return b, e
}

func parseOperation(group, action string, args []string, in io.Reader) (map[string]any, bool, error) {
	fields := map[string]any{}
	interactive := false
	prompt := false
	boolFlags := map[string]bool{"install-if-missing": true, "sign-in": true, "device": true, "sso": true, "allow": true}
	strFlags := map[string]bool{"tier": true, "stage": true, "status": true, "room": true, "target": true, "id": true, "key": true, "controller": true, "approval": true, "mode": true, "scope": true, "revision": true, "prompt": true, "after": true, "limit": true, "wait-ms": true, "since": true, "until": true, "harness": true}
	if len(args) == 0 && !terminalInput(in) {
		b, e := limitedInput(in)
		if e != nil {
			return nil, false, e
		}
		if len(bytes.TrimSpace(b)) > 0 {
			if e = operation.Decode(b, &fields); e != nil || fields == nil {
				return nil, false, errors.New("expected a JSON object")
			}
		}
		return fields, false, nil
	}
	for i := 0; i < len(args); i++ {
		k := args[i]
		if !strings.HasPrefix(k, "--") {
			field := "id"
			if group == "harness" && action != "operation" && action != "cancel" || group == "session" && action == "start" {
				field = "target"
			}
			if _, ok := fields[field]; ok {
				return nil, false, errors.New("unexpected positional argument")
			}
			fields[field] = k
			continue
		}
		k = strings.TrimPrefix(k, "--")
		switch k {
		case "json":
			continue
		case "interactive":
			interactive = true
			continue
		case "prompt-stdin":
			prompt = true
			continue
		}
		if boolFlags[k] {
			fields[strings.ReplaceAll(k, "-", "_")] = true
			continue
		}
		if !strFlags[k] || i+1 >= len(args) {
			return nil, false, fmt.Errorf("unknown or incomplete option --%s", k)
		}
		i++
		v := args[i]
		if k == "target" && group == "fanout" && action == "run" {
			list, _ := fields["targets"].([]string)
			fields["targets"] = append(list, v)
			continue
		}
		if k == "wait-ms" || k == "status" || k == "limit" || k == "after" && (group == "session" || group == "fanout") {
			n, e := strconv.ParseUint(v, 10, 63)
			if e != nil {
				return nil, false, errors.New("invalid numeric option")
			}
			fields[strings.ReplaceAll(k, "-", "_")] = n
		} else {
			fields[k] = v
		}
	}
	if prompt {
		if fields["prompt"] != nil {
			return nil, false, errors.New("choose one prompt input")
		}
		b, e := limitedInput(in)
		if e != nil {
			return nil, false, e
		}
		fields["prompt"] = string(b)
	}
	return fields, interactive, nil
}

func remoteOperation(ctx context.Context, rt service.Runtime, cwd string, q operation.Call) (json.RawMessage, error) {
	return ops.RemoteOperation(ctx, rt, cwd, q)
}

func operationCLI(ctx context.Context, home string, args []string, in io.Reader, out io.Writer) error {
	group := args[0]
	if len(args) < 2 {
		if group == "stats" {
			args = append(args, "get")
		} else if group == "jobs" || group == "harness" {
			args = append(args, "list")
		} else {
			return errors.New("specify a session or fan-out action")
		}
	}
	action := args[1]
	watch := group == "session" && action == "attach" || group == "fanout" && action == "watch"
	if watch {
		action = "events"
	}
	if !operation.Known(group, action) {
		return errors.New("unsupported operation")
	}
	if err := ops.CheckManagedSessionGuard(group, action); err != nil {
		return err
	}
	fields, interactive, e := parseOperation(group, action, args[2:], in)
	if e != nil {
		return e
	}
	cwd, e := os.Getwd()
	if e == nil {
		cwd, e = filepath.EvalSymlinks(cwd)
	}
	if e != nil {
		return errors.New("could not identify the current workspace")
	}
	raw, e := json.Marshal(fields)
	if e != nil {
		return e
	}
	encode := json.NewEncoder(out).Encode
	if group == "harness" && action == "login" && interactive {
		if !terminalInput(in) {
			return errors.New("interactive native authentication requires a terminal")
		}
		var q harnesses.Request
		if e = operation.Decode(raw, &q); e != nil {
			return e
		}
		m := harnesses.New(home)
		defer m.Close()
		op, e := m.Interactive(ctx, cwd, q, in, os.Stderr)
		if e != nil {
			return e
		}
		if e = encode(op); e != nil {
			return e
		}
		if op.Status != "ready" {
			return errors.New("native profile is not ready")
		}
		return nil
	}
	if interactive && !watch {
		return errors.New("interactive mode is available for native login or session attach")
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	if !watch {
		return ops.RunOperation(ctx, ops.OperationRequest{
			Home:       home,
			Cwd:        cwd,
			Executable: exe,
			Group:      group,
			Action:     action,
			Arguments:  raw,
		}, out)
	}
	rt, e := ops.EnsureDaemon(ctx, home, exe, group, action)
	if e != nil {
		return e
	}
	call := func(ctx context.Context, action string, f map[string]any) (json.RawMessage, error) {
		b, e := json.Marshal(f)
		if e != nil {
			return nil, e
		}
		return ops.RemoteOperation(ctx, rt, cwd, operation.Call{Command: group, Action: action, Arguments: b})
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()
	if interactive {
		if group != "session" || !terminalInput(in) {
			return errors.New("session attach --interactive requires a terminal")
		}
		claim, e := call(ctx, "claim", map[string]any{"id": fields["id"]})
		if e != nil {
			return e
		}
		var lease struct {
			Controller string `json:"controller"`
		}
		if json.Unmarshal(claim, &lease) != nil || lease.Controller == "" {
			return errors.New("could not acquire session control")
		}
		id := fields["id"]
		defer call(context.WithoutCancel(ctx), "release", map[string]any{"id": id, "controller": lease.Controller})
		go func() {
			scan := bufio.NewScanner(in)
			scan.Buffer(make([]byte, 4096), 1<<20)
			for scan.Scan() {
				line := scan.Text()
				if line == "/exit" {
					break
				}
				verb := "send"
				f := map[string]any{"id": id, "controller": lease.Controller}
				switch {
				case line == "/interrupt":
					verb = "interrupt"
				case strings.HasPrefix(line, "/approve ") || strings.HasPrefix(line, "/deny "):
					verb = "approve"
					_, a, _ := strings.Cut(line, " ")
					f["approval"] = a
					f["allow"] = strings.HasPrefix(line, "/approve ")
				default:
					f["prompt"] = line
				}
				if _, err := call(ctx, verb, f); err != nil {
					fmt.Fprintln(os.Stderr, err)
				}
			}
			cancel()
		}()
	}
	fields["wait_ms"] = 15000
	for ctx.Err() == nil {
		r, err := call(ctx, "events", fields)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		var p struct {
			Events []json.RawMessage `json:"events"`
			Next   uint64            `json:"next"`
			Gap    bool              `json:"gap"`
			Done   bool              `json:"done"`
		}
		if err = json.Unmarshal(r, &p); err != nil {
			return err
		}
		if p.Gap {
			fmt.Fprintln(os.Stderr, "Replay window expired. Showing remaining events.")
		}
		for _, event := range p.Events {
			if e = encode(event); e != nil {
				return e
			}
		}
		fields["after"] = p.Next
		if group == "fanout" && p.Done {
			result, err := call(ctx, "results", map[string]any{"id": fields["id"]})
			if err != nil {
				return err
			}
			return encode(result)
		}
	}
	return nil
}
