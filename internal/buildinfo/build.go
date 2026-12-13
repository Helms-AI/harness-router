package buildinfo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"

	bundle "github.com/Helms-AI/harness-router"
)

// Stamped by scripts/release.py. Development binaries fall back to Go's VCS metadata.
var Source string

const Protocol = 2

type Identity struct {
	Version  string   `json:"version"`
	Source   string   `json:"source"`
	Protocol int      `json:"protocol"`
	Target   string   `json:"target"`
	Go       string   `json:"go"`
	Digest   string   `json:"sha256"`
	Features []string `json:"features"`
}

var identity = sync.OnceValue(func() Identity {
	source := Source
	if source == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			dirty := false
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					source = s.Value
				case "vcs.modified":
					dirty = s.Value == "true"
				}
			}
			if dirty && source != "" {
				source += "+dirty"
			}
		}
	}
	if source == "" {
		source = "development"
	}
	h := sha256.New()
	hash := ""
	if name, e := os.Executable(); e == nil {
		if f, e := os.Open(name); e == nil {
			if _, e = io.Copy(h, f); e == nil {
				hash = hex.EncodeToString(h.Sum(nil))
			}
			f.Close()
		}
	}
	return Identity{bundle.PackageVersion(), source, Protocol, runtime.GOOS + "-" + runtime.GOARCH, runtime.Version(), hash, []string{"workspace-rules", "managed-sessions", "fanout", "native-onboarding", "paged-observability", "image-jobs"}}
})

func Current() Identity { v := identity(); v.Features = slices.Clone(v.Features); return v }
func Compare(client Identity, daemon *Identity, expected string) []string {
	var issues []string
	if expected != "" && client.Digest != expected {
		issues = append(issues, "plugin checksum does not match the CLI")
	}
	if daemon == nil {
		return append(issues, "running daemon predates capability negotiation")
	}
	if client.Protocol != daemon.Protocol {
		issues = append(issues, "CLI and daemon protocols differ")
	}
	if client.Version != daemon.Version || client.Digest == "" || client.Digest != daemon.Digest {
		issues = append(issues, "CLI and daemon builds differ")
	}
	for _, f := range client.Features {
		if !slices.Contains(daemon.Features, f) {
			issues = append(issues, "daemon missing "+f)
		}
	}
	return issues
}
func WrapperPin() string {
	for _, v := range []string{"HARNESS_ROUTER_WRAPPER_PIN", "HARNESS_ROUTER_MCP_PIN"} {
		if pin := os.Getenv(v); validPin(pin) {
			return pin
		}
	}
	for _, v := range []string{"CLAUDE_PLUGIN_ROOT", "PLUGIN_ROOT"} {
		root := os.Getenv(v)
		if !filepath.IsAbs(root) {
			continue
		}
		b, e := os.ReadFile(filepath.Join(root, "vendor", "checksums.json"))
		var pins map[string]string
		if e == nil && len(b) < 4096 && json.Unmarshal(b, &pins) == nil {
			if pin := pins[runtime.GOOS+"-"+runtime.GOARCH]; validPin(pin) {
				return pin
			}
		}
	}
	return ""
}
func validPin(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil
}
