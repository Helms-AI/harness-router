package harnesses

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/service"
)

type registry struct {
	Global     map[string]Profile            `json:"global"`
	Workspaces map[string]map[string]Profile `json:"workspaces"`
}
type ProfileView struct {
	Revision string             `json:"revision"`
	Scope    string             `json:"scope"`
	Profiles map[string]Profile `json:"profiles"`
	Sources  map[string]string  `json:"sources"`
}

func (m *Manager) readRegistry() (registry, string, error) {
	r := registry{Global: map[string]Profile{}, Workspaces: map[string]map[string]Profile{}}
	b, err := os.ReadFile(filepath.Join(m.home, "harness-profiles.json"))
	if err != nil && !os.IsNotExist(err) {
		return r, "", err
	}
	if err == nil {
		if len(b) > 256<<10 {
			return r, "", errors.New("harness profile registry exceeds limit")
		}
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF {
			return r, "", errors.New("invalid harness profile registry")
		}
	}
	digest := sha256.Sum256(b)
	return r, hex.EncodeToString(digest[:]), nil
}
func validateProfiles(ps map[string]Profile) error {
	if ps == nil || len(ps) > 48 {
		return errors.New("provide up to 48 harness profiles")
	}
	for k, p := range ps {
		if len(p.Description) > 512 || strings.ContainsRune(p.Description, 0) || !aliasRE.MatchString(k) || k == "claude-code" {
			return errors.New("invalid harness alias")
		}
		switch p.Kind {
		case "codex", "claude", "antigravity", "pi", "copilot":
		default:
			return errors.New("unknown native driver")
		}
		if p.Kind == "antigravity" && p.Model == "" || p.Model != "" && !modelRE.MatchString(p.Model) {
			return errors.New("invalid native model ID")
		}
		for _, v := range []string{p.Executable, p.Directory} {
			if v != "" && (!filepath.IsAbs(v) || filepath.Clean(v) != v || strings.ContainsAny(v, "\x00\r\n")) {
				return errors.New("native paths must be absolute, clean paths")
			}
		}
		if p.Directory != "" && p.Kind != "codex" && p.Kind != "claude" {
			return errors.New("this native harness shares its default credential store")
		}
	}
	return nil
}
func combine(r registry, cwd string) map[string]Profile {
	p := maps.Clone(defaults)
	maps.Copy(p, r.Global)
	maps.Copy(p, r.Workspaces[cwd])
	return p
}
func trustedProfile(p Profile, trusted map[string]Profile) bool {
	for _, global := range trusted {
		if global.Kind == p.Kind && global.Executable == p.Executable && global.Directory == p.Directory {
			return true
		}
	}
	return false
}

func (m *Manager) profiles(cwd string) (map[string]Profile, error) {
	r, _, err := m.readRegistry()
	if err != nil {
		return nil, err
	}
	p := combine(r, cwd)
	return p, validateProfiles(p)
}
func (m *Manager) Profiles(cwd, scope string) (ProfileView, error) {
	r, rev, err := m.readRegistry()
	if err != nil {
		return ProfileView{}, err
	}
	if scope == "" {
		scope = "global"
	}
	if scope == "global" {
		cwd = ""
	} else if scope != "workspace" {
		return ProfileView{}, errors.New("choose global or workspace scope")
	}
	view := ProfileView{Revision: rev, Scope: scope, Profiles: combine(r, cwd), Sources: map[string]string{}}
	for alias := range view.Profiles {
		source := "builtin"
		if _, ok := r.Global[alias]; ok {
			source = "global"
		}
		if _, ok := r.Workspaces[cwd][alias]; ok && cwd != "" {
			source = "workspace"
		}
		view.Sources[alias] = source
	}
	return view, validateProfiles(view.Profiles)
}

// Edits are validated against the effective registry at a single base revision.
// Workspace settings may select an already trusted executable but cannot introduce one.
func (m *Manager) SetProfile(ctx context.Context, cwd, scope, rev, alias string, p *Profile) (ProfileView, error) {
	if rev == "" || !aliasRE.MatchString(alias) {
		return ProfileView{}, errors.New("profile edit requires an alias and revision")
	}
	if scope == "" {
		scope = "global"
	}
	if scope != "workspace" && scope != "global" {
		return ProfileView{}, errors.New("unknown profile scope")
	}
	if p != nil {
		if err := validateProfiles(map[string]Profile{alias: *p}); err != nil {
			return ProfileView{}, err
		}
	}
	if err := os.MkdirAll(m.home, 0700); err != nil {
		return ProfileView{}, err
	}
	err := service.WithFileLock(ctx, filepath.Join(m.home, "harness-profiles.lock"), func() error {
		r, cur, err := m.readRegistry()
		if err != nil {
			return err
		}
		if cur != rev {
			return config.ErrRoutingConflict
		}
		if r.Global == nil {
			r.Global = map[string]Profile{}
		}
		if r.Workspaces == nil {
			r.Workspaces = map[string]map[string]Profile{}
		}
		dest := r.Global
		if scope == "workspace" {
			if cwd == "" || !filepath.IsAbs(cwd) {
				return errors.New("missing workspace")
			}
			if p != nil {
				if !trustedProfile(*p, combine(r, "")) {
					return errors.New("register native executable and credential profile globally first")
				}
			}
			dest = r.Workspaces[cwd]
			if dest == nil {
				dest = map[string]Profile{}
				r.Workspaces[cwd] = dest
			}
		}
		if p == nil {
			delete(dest, alias)
		} else {
			dest[alias] = *p
		}
		if len(dest) == 0 && scope == "workspace" {
			delete(r.Workspaces, cwd)
		}
		trusted := combine(r, "")
		for path, overrides := range r.Workspaces {
			for _, override := range overrides {
				if !trustedProfile(override, trusted) {
					return errors.New("a workspace profile still uses this global executable or credential directory")
				}
			}
			if err := validateProfiles(combine(r, path)); err != nil {
				return err
			}
		}
		if err := validateProfiles(trusted); err != nil {
			return err
		}
		b, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			return err
		}
		return config.Atomic(filepath.Join(m.home, "harness-profiles.json"), b, 0600)
	})
	if err != nil {
		return ProfileView{}, err
	}
	return m.Profiles(cwd, scope)
}
