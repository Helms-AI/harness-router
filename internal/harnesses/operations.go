package harnesses

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/service"
)

var ErrOperation = errors.New("onboarding operation is unavailable in this workspace")

type Request struct {
	Key      string   `json:"key,omitempty"`
	Target   string   `json:"target,omitempty"`
	ID       string   `json:"id,omitempty"`
	Install  bool     `json:"install_if_missing,omitempty"`
	SignIn   bool     `json:"sign_in,omitempty"`
	Device   bool     `json:"device,omitempty"`
	SSO      bool     `json:"sso,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Revision string   `json:"revision,omitempty"`
	Profile  *Profile `json:"profile,omitempty"`
}
type Operation struct {
	ID      string    `json:"id"`
	Target  string    `json:"target"`
	Action  string    `json:"action"`
	Status  string    `json:"status"`
	Message string    `json:"message,omitempty"`
	Info    *Info     `json:"harness,omitempty"`
	Updated time.Time `json:"updated"`
}
type job struct {
	Operation
	cwd     string
	request Request
	cancel  context.CancelFunc
}
type loginFunc func(context.Context, string, Profile, string, Request, io.Reader, io.Writer) error
type Manager struct {
	operationDeadline time.Duration
	home              string
	mu                sync.Mutex
	jobs              map[string]*job
	closed            bool
	wg                sync.WaitGroup
	probe             probeFunc
	locate            func(string, Profile) string
	install           func(context.Context, string, string) (string, error)
	login             loginFunc
	googleAuth        func(context.Context, string, Profile, string) string
}

func New(home string) *Manager {
	return &Manager{operationDeadline: 10 * time.Minute, home: home, jobs: map[string]*job{}, probe: probe, locate: locate, install: install, login: login, googleAuth: googleAuth}
}
func terminal(status string) bool {
	switch status {
	case "ready", "failed", "canceled", "expired", "needs-action", "installed":
		return true
	}
	return false
}
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for _, j := range m.jobs {
		j.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}
func (m *Manager) GetOperation(cwd, id string, cancel bool) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.cwd != cwd {
		return Operation{}, ErrOperation
	}
	if cancel && !terminal(j.Status) {
		j.cancel()
		j.Status = "canceled"
		j.Updated = time.Now().UTC()
	}
	return j.Operation, nil
}
func (m *Manager) set(j *job, status, message string, info *Info) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.Status == "canceled" {
		return
	}
	j.Status = status
	j.Message = message
	j.Info = info
	j.Updated = time.Now().UTC()
}
func (m *Manager) Start(cwd, action string, q Request) (Operation, error) {
	p, err := m.profile(cwd, q.Target)
	if err != nil {
		return Operation{}, err
	}
	switch action {
	case "install":
		q.Install = true
	case "login":
		q.SignIn = true
	case "ensure":
	default:
		return Operation{}, errors.New("unknown onboarding action")
	}
	if len(q.Key) > 160 {
		return Operation{}, errors.New("onboarding request key exceeds 160 bytes")
	}
	if q.Device {
		return Operation{}, errors.New("device codes require the private terminal command harness login --interactive --device")
	}
	if q.SSO && p.Kind != "claude" {
		return Operation{}, errors.New("SSO selection requires Claude Code")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Operation{}, errors.New("onboarding manager closed")
	}
	active := 0
	for id, j := range m.jobs {
		done := terminal(j.Status)
		if done && time.Since(j.Updated) > 15*time.Minute {
			delete(m.jobs, id)
			continue
		}
		same := j.cwd == cwd && j.Target == q.Target && j.Action == action && j.request.Install == q.Install && j.request.SignIn == q.SignIn && j.request.SSO == q.SSO
		if q.Key != "" && j.cwd == cwd && j.request.Key == q.Key {
			if !same {
				return Operation{}, errors.New("onboarding request key already used with different arguments")
			}
			return j.Operation, nil
		}
		if done {
			continue
		}
		active++
		if same && q.Key == "" {
			return j.Operation, nil
		}

	}
	if active >= 16 || len(m.jobs) >= 2048 {
		return Operation{}, errors.New("onboarding operation limit reached")
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.operationDeadline)
	j := &job{Operation: Operation{ID: config.Random()[:32], Target: q.Target, Action: action, Status: "queued", Updated: time.Now().UTC()}, cwd: cwd, request: q, cancel: cancel}
	m.jobs[j.ID] = j
	m.wg.Add(1)
	go func() { defer m.wg.Done(); defer cancel(); m.execute(ctx, j, p, nil, io.Discard) }()
	return j.Operation, nil
}

// Ensure waits for an explicitly authorized operation. A disconnected observer
// leaves shared native consent and installation under the supervisor's control.
func (m *Manager) Ensure(ctx context.Context, cwd string, q Request) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	op, err := m.Start(cwd, "ensure", q)
	if err != nil {
		return Info{}, err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for !terminal(op.Status) {
		select {
		case <-ctx.Done():
			return Info{}, ctx.Err()
		case <-ticker.C:
			op, err = m.GetOperation(cwd, op.ID, false)
			if err != nil {
				return Info{}, err
			}
		}
	}
	if op.Info != nil {
		return *op.Info, nil
	}
	return Info{}, errors.New("native onboarding " + op.Status + ": " + op.Message)
}

func login(ctx context.Context, cwd string, p Profile, exe string, req Request, in io.Reader, out io.Writer) error {
	var args []string
	switch p.Kind {
	case "codex":
		args = []string{"login"}
		if req.Device {
			args = append(args, "--device-auth")
		}
	case "claude":
		args = []string{"auth", "login"}
		if req.SSO {
			args = append(args, "--sso")
		}
	case "antigravity":
		args = []string{"acp", "--login"}
	default:
		return errors.New("native sign-in unavailable")
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	copyEnvironmentTo(cmd, cwd, p)
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return errors.New("native sign-in did not complete")
	}
	return nil
}

// Private terminal mode connects the native process directly to its owner.
// The device code, OAuth URL and provider diagnostics are never returned by API/MCP.
func (m *Manager) Interactive(ctx context.Context, cwd string, q Request, in io.Reader, out io.Writer) (Operation, error) {
	p, err := m.profile(cwd, q.Target)
	if err != nil {
		return Operation{}, err
	}
	if q.Device && p.Kind != "codex" || q.SSO && p.Kind != "claude" {
		return Operation{}, errors.New("the selected native login option is unsupported")
	}
	q.SignIn = true
	j := &job{Operation: Operation{ID: config.Random()[:32], Target: q.Target, Action: "login", Status: "queued"}, cwd: cwd, request: q}
	m.execute(ctx, j, p, in, out)
	return j.Operation, nil
}

func (m *Manager) execute(ctx context.Context, j *job, p Profile, in io.Reader, out io.Writer) {
	fail := func(msg string) {
		if ctx.Err() != nil {
			status := "canceled"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				status = "expired"
			}
			m.set(j, status, "Native onboarding ended.", nil)
			return
		}
		m.set(j, "failed", msg, nil)
	}
	dir := filepath.Join(m.home, "native", "locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		fail("Cannot initialize native onboarding state.")
		return
	}
	var info Info
	if j.request.Install {
		m.set(j, "installing", "Checking the reviewed native release.", nil)
		err := service.WithFileLock(ctx, filepath.Join(dir, p.Kind+".lock"), func() error {
			if m.locate(m.home, p) != "" {
				return nil
			}
			if p.Executable != "" {
				return errors.New("the configured executable is missing; correct its global profile")
			}
			_, err := m.install(ctx, m.home, p.Kind)
			return err
		})
		if err != nil {
			fail(err.Error())
			return
		}
	}
	info = m.inspect(ctx, j.cwd, j.Target, p)
	if ctx.Err() != nil {
		fail("")
		return
	}
	if !info.Installed || info.NativeProtocol == "" {
		m.set(j, "needs-action", info.Next, &info)
		return
	}
	if j.request.SignIn && info.Auth == "signed-out" {
		key := sha256.Sum256([]byte(p.Kind + "\x00" + p.Directory))
		err := service.WithFileLock(ctx, filepath.Join(dir, "login-"+hex.EncodeToString(key[:16])+".lock"), func() error {
			info = m.inspect(ctx, j.cwd, j.Target, p)
			if info.Auth != "signed-out" {
				return nil
			}
			if p.Kind == "claude" && p.Directory != "" && in == nil {
				// Keyless Console credentials can be shared across config roots.
				// Account selection for another profile belongs to the initiating terminal.
				return errors.New("use harness login --interactive for a separate Claude account")
			}
			m.set(j, "awaiting-user", "Complete sign-in with the native provider. For a device or text-only flow, use harness login --interactive in a private terminal.", nil)
			return m.login(ctx, j.cwd, p, info.Executable, j.request, in, out)
		})
		if err != nil {
			fail(err.Error())
			return
		}
		info = m.inspect(ctx, j.cwd, j.Target, p)
	}
	if ctx.Err() != nil {
		fail("")
		return
	}
	switch {
	case info.Ready:
		m.set(j, "ready", "Native harness ready.", &info)
	case j.Action == "install" && info.Installed:
		m.set(j, "installed", info.Next, &info)
	default:
		m.set(j, "needs-action", strings.ReplaceAll(info.Next, "-", " "), &info)
	}
}
