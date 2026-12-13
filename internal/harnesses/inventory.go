package harnesses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

var versionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$`)
var versionWord = regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?\b`)
var aliasRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var modelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

type Profile struct {
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind"`
	Model       string `json:"model,omitempty"`
	Directory   string `json:"profile_dir,omitempty"`
	Executable  string `json:"executable,omitempty"`
	Access      string `json:"access,omitempty"`
}

var defaults = map[string]Profile{
	"codex": {Kind: "codex"}, "claude": {Kind: "claude"}, "gemini-neon": {Kind: "antigravity", Model: "gemini-4-neon-medium"},
	"pi": {Kind: "pi"}, "copilot": {Kind: "copilot"},
}

type Info struct {
	Target         string   `json:"target"`
	Kind           string   `json:"kind"`
	Installed      bool     `json:"installed"`
	Executable     string   `json:"executable,omitempty"`
	Version        string   `json:"version,omitempty"`
	ProfileDir     string   `json:"profile_dir,omitempty"`
	Model          string   `json:"model,omitempty"`
	ModelState     string   `json:"model_state"`
	Auth           string   `json:"auth"`
	Ready          bool     `json:"ready"`
	Next           string   `json:"next_action,omitempty"`
	NativeProtocol string   `json:"native_protocol,omitempty"`
	Features       []string `json:"capabilities,omitempty"`
}

func executableName(kind string) string {
	if kind == "antigravity" {
		kind = "agy"
	}
	if runtime.GOOS == "windows" {
		return kind + ".exe"
	}
	return kind
}

// Search absolute, named locations only. A daemon and a shell may have different PATHs.
func locate(home string, p Profile) string {
	name := executableName(p.Kind)
	candidates := []string{p.Executable}
	if p.Executable == "" {
		candidates = []string{filepath.Join(home, "native", "bin", name)}
		for _, d := range filepath.SplitList(os.Getenv("PATH")) {
			if filepath.IsAbs(d) {
				candidates = append(candidates, filepath.Join(d, name))
			}
		}
		if user, err := os.UserHomeDir(); err == nil {
			candidates = append(candidates, filepath.Join(user, ".local", "bin", name))
		}
		if runtime.GOOS == "darwin" {
			candidates = append(candidates, filepath.Join("/opt/homebrew/bin", name), filepath.Join("/usr/local/bin", name))
		}
	}
	for _, p := range candidates {
		if filepath.IsAbs(p) {
			if f, e := os.Stat(p); e == nil && f.Mode().IsRegular() && (runtime.GOOS == "windows" || f.Mode().Perm()&0111 != 0) {
				return filepath.Clean(p)
			}
		}
	}
	return ""
}

// Env forwards native user identity and platform services. Router secrets and
// provider API-key overrides from the decision gateway never reach native CLIs.
func Env(kind, profile string) []string {
	keys := []string{"HOME", "USER", "LOGNAME", "PATH", "SHELL", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL", "TERM", "DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "SYSTEMROOT", "COMSPEC", "PATHEXT", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE", "NODE_EXTRA_CA_CERTS"}
	field := map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"}[kind]
	if field != "" {
		keys = append(keys, field)
	}
	env := []string{"NO_COLOR=1"}
	for _, key := range keys {
		s, ok := os.LookupEnv(key)
		if key == field && profile != "" {
			s, ok = profile, true
		}
		if ok {
			env = append(env, key+"="+s)
		}
	}
	return env
}

type outputLimit struct{ bytes.Buffer }

func (w *outputLimit) Write(p []byte) (int, error) {
	n := len(p)
	if rem := (192 << 10) - w.Len(); rem > 0 {
		w.Buffer.Write(p[:min(n, rem)])
	}
	return n, nil
}

type probeFunc func(context.Context, string, Profile, string, ...string) (string, error)

func probe(ctx context.Context, cwd string, p Profile, exe string, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, argv...)
	cmd.Dir = cwd
	cmd.Env = Env(p.Kind, p.Directory)
	var b outputLimit
	cmd.Stdout = &b
	cmd.Stderr = &b
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return b.String(), err
}

func newInfo(target string, p Profile) Info {
	return Info{Target: target, Kind: p.Kind, ProfileDir: p.Directory, Model: p.Model, ModelState: "unknown", Auth: "unknown"}
}
func (m *Manager) inspect(ctx context.Context, cwd, alias string, p Profile) Info {
	out := newInfo(alias, p)
	out.Executable = m.locate(m.home, p)
	if out.Executable == "" {
		out.Next = "install"
		return out
	}
	out.Installed = true
	run := func(argv ...string) (string, error) { return m.probe(ctx, cwd, p, out.Executable, argv...) }
	v, err := run("--version")
	out.Version = versionWord.FindString(v)
	if err != nil || out.Version == "" {
		out.Next = "check-executable"
		return out
	}
	switch p.Kind {
	case "codex":
		flags, e := run("app-server", "--help")
		if e != nil || !strings.Contains(flags, "app-server") {
			out.Next = "upgrade"
			return out
		}
		out.NativeProtocol = "codex-app-server"
		out.Features = []string{"stream", "resume", "interrupt", "approvals"}
		s, e := run("login", "status")
		lower := strings.ToLower(s)
		if strings.Contains(lower, "not logged in") || strings.Contains(lower, "not signed in") {
			out.Auth = "signed-out"
		} else if e == nil && strings.Contains(lower, "logged in") {
			out.Auth = "signed-in"
		}
	case "claude":
		flags, e := run("--help")
		if e != nil || !strings.Contains(flags, "--include-partial-messages") || !strings.Contains(flags, "--resume") {
			out.Next = "upgrade"
			return out
		}
		out.NativeProtocol = "claude-stream-json"
		out.Features = []string{"stream", "resume", "interrupt"}
		if strings.Contains(flags, "--permission-prompt") {
			out.Features = append(out.Features, "approvals")
		}
		s, _ := run("auth", "status", "--json")
		var state struct {
			LoggedIn   *bool  `json:"loggedIn"`
			AuthMethod string `json:"authMethod"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(s)), &state) == nil && state.LoggedIn != nil {
			out.Auth = "signed-out"
			if *state.LoggedIn {
				out.Auth = "signed-in"
			}
		}
	case "antigravity":
		flags, e := run("acp", "--help")
		if e != nil || !strings.Contains(flags, "--login") {
			out.Next = "upgrade"
			return out
		}
		out.NativeProtocol = "antigravity-acp"
		out.Features = []string{"stream", "approvals"}
		s, e := run("models")
		lower := strings.ToLower(s)
		if e != nil {
			if strings.Contains(lower, "auth") || strings.Contains(lower, "sign in") || strings.Contains(lower, "login") {
				out.Auth = "signed-out"
			}
			out.Next = "login"
			if out.Auth == "unknown" {
				out.Next = "check-native-status"
			}
			return out
		}
		out.ModelState = "unavailable"
		for _, line := range strings.Split(s, "\n") {
			f := strings.Fields(line)
			for _, field := range f {
				if p.Model != "" && field == p.Model {
					out.ModelState = "available"
					break
				}
			}
		}
		// The catalog alone can exist before login. A native auth probe must
		// independently confirm the current account before dispatch.
		out.Auth = m.googleAuth(ctx, cwd, p, out.Executable)
	default:
		out.Next = "native-driver-unavailable"
		return out
	}
	if out.Auth != "signed-in" {
		out.Next = "login"
		if out.Auth == "unknown" {
			out.Next = "check-native-status"
		}
		return out
	}
	if p.Kind != "antigravity" {
		if p.Model == "" {
			out.ModelState = "native-default"
		} else {
			out.ModelState = "check-on-start"
		}
	}
	if out.ModelState == "unavailable" {
		out.Next = "choose-entitled-model"
		return out
	}
	out.Ready = true
	return out
}

func (m *Manager) List(ctx context.Context, cwd string) ([]Info, error) {
	profiles, err := m.profiles(cwd)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Info, len(names))
	// Probes can start native processes. Bound the concurrency on large registries.
	tasks := make(chan int, len(names))
	for i := range names {
		tasks <- i
	}
	close(tasks)
	done := make(chan bool, 3)
	for range 3 {
		go func() {
			for i := range tasks {
				out[i] = m.inspect(ctx, cwd, names[i], profiles[names[i]])
			}
			done <- true
		}()
	}
	for range 3 {
		<-done
	}
	return out, nil
}
func (m *Manager) Get(ctx context.Context, cwd, target string) (Info, error) {
	p, err := m.profile(cwd, target)
	if err != nil {
		return Info{}, err
	}
	return m.inspect(ctx, cwd, target, p), nil
}
func (m *Manager) profile(cwd, target string) (Profile, error) {
	ps, err := m.profiles(cwd)
	if err != nil {
		return Profile{}, err
	}
	if target == "claude-code" {
		target = "claude"
	}
	p, ok := ps[target]
	if !ok {
		return Profile{}, errors.New("unknown harness profile")
	}
	return p, nil
}
func copyEnvironmentTo(cmd *exec.Cmd, cwd string, p Profile) {
	cmd.Dir = cwd
	cmd.Env = Env(p.Kind, p.Directory)
	cmd.WaitDelay = 2 * time.Second
}

// The native usage command verifies account authentication without creating a
// conversation. Only its success or an explicit sign-in requirement is retained.
func googleAuth(ctx context.Context, cwd string, p Profile, exe string) string {
	data, err := probe(ctx, cwd, p, exe, "usage", "--json")
	if err == nil && json.Valid([]byte(strings.TrimSpace(data))) {
		return "signed-in"
	}
	diagnostic := strings.ToLower(data)
	if strings.Contains(diagnostic, "sign in") || strings.Contains(diagnostic, "log in") || strings.Contains(diagnostic, "not authenticated") {
		return "signed-out"
	}
	return "unknown"
}
