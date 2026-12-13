package sessions

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type object = map[string]any
type nativeDriver struct{}

// Keep one extra byte so the manager can distinguish a clipped answer from
// one exactly at the limit, even when the last native chunk crosses it.
func appendFinal(dst *strings.Builder, text string) {
	dst.WriteString(text[:min(len(text), maxFinal+1-dst.Len())])
}

// Native environments are selected by allowlist. Router secrets, API keys,
// provider override URLs and tool-injection variables cannot cross this boundary.
func nativeEnv(t Target) []string {
	var env []string
	for _, key := range []string{"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "LC_CTYPE", "SYSTEMROOT", "SystemRoot", "WINDIR", "COMSPEC", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMFILES", "PATHEXT", "SSL_CERT_FILE", "SSL_CERT_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	if key, value := nativeProfile(t); key != "" && value != "" {
		env = append(env, key+"="+value)
	}
	return env
}

func nativeProfile(t Target) (string, string) {
	key := map[string]string{"codex": "CODEX_HOME", "claude": "CLAUDE_CONFIG_DIR"}[t.Kind]
	if t.ProfileDir != "" || key == "" {
		return key, t.ProfileDir
	}
	return key, os.Getenv(key)
}

type nativeProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	read      chan object
	scanDone  chan struct{}
	done      chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	writeMu   sync.Mutex
	next      int
	terminate func()
}

func launch(spec Spec, args ...string) (*nativeProcess, error) {
	if !filepath.IsAbs(spec.Target.Executable) || spec.Target.ProfileDir != "" && !filepath.IsAbs(spec.Target.ProfileDir) {
		return nil, fmt.Errorf("%w: invalid native executable or profile", ErrUnavailable)
	}
	if spec.Target.Kind == "antigravity" {
		tmp, err := os.MkdirTemp("", "harness-router-session-")
		if err != nil {
			return nil, err
		}
		spec.TempDir, err = filepath.EvalSymlinks(tmp)
		if err != nil {
			os.RemoveAll(tmp)
			return nil, err
		}
	}
	cleanTemp := func() {
		if spec.TempDir != "" {
			os.RemoveAll(spec.TempDir)
		}
	}
	started := false
	defer func() {
		if !started {
			cleanTemp()
		}
	}()
	cmd, err := confinedCommand(spec, args)
	if err != nil {
		return nil, err
	}
	cmd.Dir = spec.Directory
	cmd.Env = append(nativeEnv(spec.Target), "HARNESS_ROUTER_MANAGED_SESSION="+spec.SessionID, "HARNESS_ROUTER_DISPATCH="+spec.DispatchToken)
	if spec.RouterHome != "" {
		cmd.Env = append(cmd.Env, "HARNESS_ROUTER_HOME="+spec.RouterHome)
	}
	if spec.TempDir != "" {
		cmd.Env = append(cmd.Env, "TMPDIR="+spec.TempDir, "TMP="+spec.TempDir, "TEMP="+spec.TempDir)
	}
	cmd.Stderr = io.Discard
	prepareProcess(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// An independent pipe avoids exec.Wait closing unread output from short-lived children.
	reader, writer, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	cmd.Stdout = writer
	if err = cmd.Start(); err != nil {
		reader.Close()
		writer.Close()
		in.Close()
		return nil, fmt.Errorf("%w: native executable could not start", ErrUnavailable)
	}
	writer.Close()
	terminate, err := ownProcess(cmd)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		reader.Close()
		in.Close()
		return nil, fmt.Errorf("%w: native process containment failed", ErrUnavailable)
	}
	p := &nativeProcess{cmd: cmd, stdin: in, read: make(chan object, 64), scanDone: make(chan struct{}), done: make(chan struct{}), closed: make(chan struct{}), terminate: func() { terminate(); cleanTemp() }}
	go func() {
		defer close(p.scanDone)
		defer close(p.read)
		defer reader.Close()
		sc := bufio.NewScanner(reader)
		sc.Buffer(make([]byte, 16384), 2<<20)
		for sc.Scan() {
			var msg object
			dec := json.NewDecoder(strings.NewReader(sc.Text()))
			dec.UseNumber()
			if dec.Decode(&msg) != nil || msg == nil {
				return
			}
			select {
			case p.read <- msg:
			case <-p.closed:
				return
			}
		}
	}()
	go func() { cmd.Wait(); close(p.done) }()
	started = true
	return p, nil
}

func (p *nativeProcess) close() {
	p.closeOnce.Do(func() { close(p.closed); p.stdin.Close(); p.terminate(); <-p.done; <-p.scanDone })
}
func (p *nativeProcess) send(v object) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := json.NewEncoder(p.stdin).Encode(v); err != nil {
		return errors.New("native process input closed")
	}
	return nil
}
func (p *nativeProcess) recv(ctx context.Context) (object, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case v, ok := <-p.read:
		if !ok {
			return nil, fmt.Errorf("%w: native process ended before its protocol reply", ErrUnavailable)
		}
		return v, nil
	}
}
func at(v object, keys ...string) any {
	var a any = v
	for _, k := range keys {
		m, ok := a.(map[string]any)
		if !ok {
			return nil
		}
		a = m[k]
	}
	return a
}
func str(v object, keys ...string) string { x, _ := at(v, keys...).(string); return x }
func obj(v object, keys ...string) object { x, _ := at(v, keys...).(map[string]any); return x }
func list(v object, keys ...string) []any { x, _ := at(v, keys...).([]any); return x }
func num(v object, k string) *int64 {
	n, ok := v[k].(json.Number)
	if !ok {
		return nil
	}
	i, err := n.Int64()
	if err != nil || i < 0 {
		return nil
	}
	return &i
}

type rpc struct {
	p       *nativeProcess
	jsonrpc bool
}

func (r rpc) write(v object) error {
	if r.jsonrpc {
		v["jsonrpc"] = "2.0"
	}
	return r.p.send(v)
}
func (r rpc) notify(method string, params object) error {
	return r.write(object{"method": method, "params": params})
}
func (r rpc) call(ctx context.Context, method string, params object, handle func(object) error) (object, error) {
	r.p.next++
	id := r.p.next
	if err := r.write(object{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	for {
		v, err := r.p.recv(ctx)
		if err != nil {
			return nil, err
		}
		if _, request := v["method"]; !request && fmt.Sprint(v["id"]) == strconv.Itoa(id) {
			if v["error"] != nil {
				return nil, fmt.Errorf("%w: native %s request was rejected", ErrUnavailable, method)
			}
			out, _ := v["result"].(map[string]any)
			return out, nil
		}
		if handle != nil {
			if err = handle(v); err != nil {
				return nil, err
			}
		} else if v["method"] != nil && v["id"] != nil {
			_ = r.unsupported(v)
		}
	}
}
func (r rpc) unsupported(v object) error {
	return r.write(object{"id": v["id"], "error": object{"code": -32601, "message": "Client method unavailable"}})
}
func (nativeDriver) Open(ctx context.Context, spec Spec) (Conversation, error) {
	switch spec.Target.Kind {
	case "codex":
		return openCodex(ctx, spec)
	case "claude":
		return openClaude(ctx, spec)
	case "antigravity":
		return openAntigravity(ctx, spec)
	default:
		return nil, fmt.Errorf("%w: unknown native session driver", ErrUnavailable)
	}
}
func startup(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, 30*time.Second)
}
