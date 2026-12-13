// Package adapters attaches coding harnesses by interpreting user-extensible YAML.
package adapters

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	bundled "github.com/Helms-AI/harness-router/adapters"
	"gopkg.in/yaml.v3"
)

type Detect struct {
	Executables []string `yaml:"executables"`
	Config      string   `yaml:"config"`
	RootEnv     string   `yaml:"config_root_env"`
}
type Manifest struct {
	Name      string `yaml:"name"`
	Detect    Detect `yaml:"detect"`
	Protocol  string `yaml:"protocol"`
	Strategy  string `yaml:"config_strategy"`
	Workspace string `yaml:"workspace_context"`
	Attach    struct {
		File     string                    `yaml:"file"`
		Settings map[string]string         `yaml:"settings"`
		Wrapper  bool                      `yaml:"wrapper"`
		Entries  map[string]map[string]any `yaml:"entries"`
	} `yaml:"attach"`
	Run struct {
		Args []string          `yaml:"args"`
		Env  map[string]string `yaml:"env"`
	} `yaml:"run"`
	Detach struct {
		Restore bool `yaml:"restore"`
	} `yaml:"detach"`
	Quirks []string `yaml:"quirks"`
}

var slug = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$")
var envName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

func loadFS(source fs.FS, dst map[string]Manifest) error {
	entries, e := fs.ReadDir(source, ".")
	if e != nil {
		return e
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		b, e := fs.ReadFile(source, entry.Name())
		if e != nil {
			return e
		}
		var m Manifest
		d := yaml.NewDecoder(bytes.NewReader(b))
		d.KnownFields(true)
		if e = d.Decode(&m); e != nil {
			return fmt.Errorf("%s: %w", entry.Name(), e)
		}
		if !slug.MatchString(m.Name) || len(m.Detect.Executables) == 0 || entry.Name() != m.Name+".yaml" {
			return fmt.Errorf("invalid name or executable in %s", entry.Name())
		}
		if m.Attach.File != "" && (filepath.Base(m.Attach.File) != m.Attach.File || m.Attach.File == "." || m.Attach.File == "..") {
			return fmt.Errorf("%s: attach.file must be a filename", m.Name)
		}
		switch m.Protocol {
		case "anthropic", "chat", "responses", "gemini":
		default:
			return fmt.Errorf("%s: unsupported wire protocol", m.Name)
		}
		switch m.Strategy {
		case "env", "wrapper":
		case "json-patch", "toml-patch":
			if m.Detect.Config == "" || len(m.Attach.Entries) == 0 || !m.Detach.Restore {
				return fmt.Errorf("%s: patch needs config path, entries and restoration", m.Name)
			}
		default:
			return fmt.Errorf("%s: unsupported config_strategy", m.Name)
		}
		if m.Workspace != "path" && m.Workspace != "header" {
			return errors.New("workspace_context must be path or header")
		}
		for _, x := range m.Detect.Executables {
			if x == "" || filepath.Base(x) != x {
				return fmt.Errorf("invalid executable %q", x)
			}
		}
		for k := range m.Run.Env {
			if !envName.MatchString(k) {
				return fmt.Errorf("invalid environment name %q", k)
			}
		}
		dst[m.Name] = m
	}
	return nil
}
func Load(home string) (map[string]Manifest, error) {
	m := map[string]Manifest{}
	if e := loadFS(bundled.Files, m); e != nil {
		return nil, e
	}
	dir := filepath.Join(home, "adapters")
	if _, e := os.Stat(dir); e == nil {
		if e := loadFS(os.DirFS(dir), m); e != nil {
			return nil, e
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	return m, nil
}
func (m Manifest) executable() (string, error) {
	for _, p := range m.Detect.Executables {
		if bin, e := exec.LookPath(p); e == nil {
			return bin, nil
		}
	}
	return "", fmt.Errorf("%s executable unavailable (tried %s)", m.Name, strings.Join(m.Detect.Executables, ", "))
}
func (m Manifest) path() (string, error) {
	p := m.Detect.Config
	if p == "" {
		return "", nil
	}
	if root := os.Getenv(m.Detect.RootEnv); root != "" {
		return filepath.Join(root, filepath.Base(p)), nil
	}
	if strings.HasPrefix(p, "~/") {
		h, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		return filepath.Join(h, p[2:]), nil
	}
	return filepath.Abs(p)
}
func ordered(m map[string]Manifest) []string {
	s := make([]string, 0, len(m))
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}
