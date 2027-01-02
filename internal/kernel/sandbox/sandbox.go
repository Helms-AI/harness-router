// Package sandbox starts a process confined by the platform's sandbox.
//
// Command does not start the target directly. It runs the router binary as
// the shim "__sandbox-exec". The shim runs outside any profile: it locks its
// OS thread, refuses an inherited socket descriptor above 2, applies the
// platform rules, sets the limits last and then replaces itself with the
// target. On macOS it replaces itself with /usr/bin/sandbox-exec and a profile
// the kernel composes. On Linux (amd64, arm64) it applies a Landlock ruleset
// for the spec's files, then installs a seccomp filter. A Linux spec that
// names files needs Landlock ABI 3 or later; without it Command returns
// ErrUnavailable. Every other system returns ErrUnavailable. Confinement fails
// closed: if the shim cannot apply a rule, the target never starts.
package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

// ErrUnavailable means this system cannot confine a process.
var ErrUnavailable = errors.New("sandbox: confinement unavailable")

// shimArg is the router subcommand that runs the shim.
const shimArg = "__sandbox-exec"

// shimExitCode is the shim's exit status when it refuses to start the target.
const shimExitCode = 125

// Files lists the paths a sandboxed process may use. Every path is absolute
// and is resolved with filepath.EvalSymlinks; a missing path is an error.
type Files struct {
	Read  []string // read, including everything below a directory
	Write []string // read and write, including everything below a directory
	Exec  []string // executable files, such as an interpreter
}

// Limits are per-process resource limits. A zero field takes the default.
// Core dumps are always disabled.
type Limits struct {
	CPUSeconds   uint64
	OpenFiles    uint64
	FileSize     uint64 // bytes
	AddressSpace uint64 // bytes; enforced on Linux only
}

// DefaultLimits leaves room for V8 and wasm address space reservations.
var DefaultLimits = Limits{
	CPUSeconds:   120,
	OpenFiles:    256,
	FileSize:     1 << 30,
	AddressSpace: 32 << 30,
}

// Spec describes one sandboxed process.
type Spec struct {
	// Argv is the target and its arguments. A relative Argv[0] is found
	// with exec.LookPath.
	Argv []string
	Dir  string
	// Env is the target's whole environment. Nil means an empty
	// environment, never the router's.
	Env   []string
	Files Files
	// DenyNetwork denies every socket family. When false, IPv4 and IPv6
	// stay open; Unix sockets stay closed on Linux.
	DenyNetwork bool
	Limits      Limits
	// ExtraFiles are passed to the target as descriptors 3 and up. They must
	// be regular files.
	ExtraFiles []*os.File
	// Router is the router binary that runs the shim. Empty means this
	// executable. Every profile allows it, so a probe can run under the
	// target's exact rules.
	Router string
}

// config is everything the shim needs, resolved by Command. The shim receives
// it as one JSON argument and checks it again.
type config struct {
	Router      string   `json:"router"`
	Target      string   `json:"target"`
	Read        []string `json:"read,omitempty"`
	Write       []string `json:"write,omitempty"`
	Exec        []string `json:"exec,omitempty"`
	Dir         string   `json:"dir,omitempty"`
	DenyNetwork bool     `json:"deny_network"`
	Limits      Limits   `json:"limits"`
}

// Command returns a command that runs spec.Argv confined. The caller sets
// Stdin, Stdout and Stderr and starts it. It returns ErrUnavailable where
// the platform cannot confine the process.
func Command(spec Spec) (*exec.Cmd, error) {
	c, err := newConfig(spec)
	if err != nil {
		return nil, err
	}
	if err := checkPlatform(c); err != nil {
		return nil, err
	}
	for _, f := range spec.ExtraFiles {
		if f == nil {
			return nil, errors.New("sandbox: nil extra file")
		}
		st, err := f.Stat()
		if err != nil {
			return nil, fmt.Errorf("sandbox: extra file: %w", err)
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("sandbox: extra file %s is not a regular file", f.Name())
		}
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(c.Router, append([]string{shimArg, string(raw), "--"}, spec.Argv...)...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.ExtraFiles = append([]*os.File(nil), spec.ExtraFiles...)
	return cmd, nil
}

func newConfig(spec Spec) (*config, error) {
	if len(spec.Argv) == 0 || spec.Argv[0] == "" {
		return nil, errors.New("sandbox: empty argv")
	}
	target, err := resolveExecutable(spec.Argv[0])
	if err != nil {
		return nil, err
	}
	router := spec.Router
	if router == "" {
		if router, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("sandbox: router binary: %w", err)
		}
	}
	if router, err = resolveExecutable(router); err != nil {
		return nil, err
	}
	c := &config{Router: router, Target: target, DenyNetwork: spec.DenyNetwork, Limits: withDefaults(spec.Limits)}
	if c.Read, err = resolvePaths(spec.Files.Read); err != nil {
		return nil, err
	}
	if c.Write, err = resolvePaths(spec.Files.Write); err != nil {
		return nil, err
	}
	if c.Exec, err = resolvePaths(spec.Files.Exec); err != nil {
		return nil, err
	}
	if spec.Dir != "" {
		if c.Dir, err = resolvePath(spec.Dir); err != nil {
			return nil, err
		}
	}
	return c, c.check()
}

func withDefaults(l Limits) Limits {
	pick := func(v, d uint64) uint64 {
		if v == 0 {
			return d
		}
		return v
	}
	return Limits{
		CPUSeconds:   pick(l.CPUSeconds, DefaultLimits.CPUSeconds),
		OpenFiles:    pick(l.OpenFiles, DefaultLimits.OpenFiles),
		FileSize:     pick(l.FileSize, DefaultLimits.FileSize),
		AddressSpace: pick(l.AddressSpace, DefaultLimits.AddressSpace),
	}
}

func resolveExecutable(name string) (string, error) {
	p := name
	if !filepath.IsAbs(p) {
		var err error
		if p, err = exec.LookPath(name); err != nil {
			return "", fmt.Errorf("sandbox: %w", err)
		}
	}
	p, err := resolvePath(p)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("sandbox: %w", err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("sandbox: %s is not an executable file", p)
	}
	return p, nil
}

func resolvePaths(in []string) ([]string, error) {
	var out []string
	for _, p := range in {
		r, err := resolvePath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func resolvePath(p string) (string, error) {
	if err := checkPath(p); err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("sandbox: %w", err)
	}
	return r, checkPath(r)
}

// checkPath accepts only absolute, clean paths that a profile can quote
// without escapes: no control characters, quotes or backslashes.
func checkPath(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("sandbox: path %q is not absolute and clean", p)
	}
	if !utf8.ValidString(p) {
		return fmt.Errorf("sandbox: path %q is not valid UTF-8", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return fmt.Errorf("sandbox: path %q has a character a profile cannot quote", p)
		}
	}
	return nil
}

// check validates a config again in the shim, which trusts nothing it parses.
func (c *config) check() error {
	for _, p := range append(append(append([]string{c.Router, c.Target}, c.Read...), c.Write...), c.Exec...) {
		if err := checkPath(p); err != nil {
			return err
		}
	}
	if c.Dir != "" {
		if err := checkPath(c.Dir); err != nil {
			return err
		}
	}
	if c.Limits.CPUSeconds == 0 || c.Limits.OpenFiles == 0 || c.Limits.FileSize == 0 || c.Limits.AddressSpace == 0 {
		return errors.New("sandbox: zero limit")
	}
	return nil
}

// MaybeRunShim runs the shim and never returns when this process was started
// as "__sandbox-exec". Call it first in main and in every TestMain of a
// package that starts sandboxed processes. Otherwise it returns at once.
func MaybeRunShim() {
	if len(os.Args) < 2 || os.Args[1] != shimArg {
		return
	}
	runtime.LockOSThread()
	err := runShim(os.Args[2:])
	// runShim returns only on failure: the target never started.
	fmt.Fprintf(os.Stderr, "harness-router sandbox: %v\n", err)
	os.Exit(shimExitCode)
}

// runShim parses "[<config>] -- <argv>...". Without a config it grants no
// files, no network and the default limits. On Linux, Landlock applies only
// when the config lists Files, so a spec without Files is confined by seccomp
// and limits alone: callers that launch plugins must always pass Files.
func runShim(args []string) error {
	var c *config
	if len(args) > 0 && args[0] != "--" {
		dec := json.NewDecoder(strings.NewReader(args[0]))
		dec.DisallowUnknownFields()
		c = new(config)
		if err := dec.Decode(c); err != nil {
			return fmt.Errorf("bad config: %w", err)
		}
		args = args[1:]
	}
	if len(args) < 2 || args[0] != "--" {
		return errors.New("usage: __sandbox-exec [<config>] -- <argv>...")
	}
	argv := args[1:]
	if c == nil {
		var err error
		if c, err = newConfig(Spec{Argv: argv, DenyNetwork: true}); err != nil {
			return err
		}
	}
	if err := c.check(); err != nil {
		return err
	}
	if err := checkPlatform(c); err != nil {
		return err
	}
	if err := refuseInheritedSockets(); err != nil {
		return err
	}
	return execConfined(c, argv)
}
