package adapters

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/pelletier/go-toml/v2"
)

type attachment struct {
	Settings    map[string]string         `json:"settings,omitempty"`
	Prefix      string                    `json:"toml_prefix,omitempty"`
	Path        string                    `json:"path,omitempty"`
	Existed     bool                      `json:"existed,omitempty"`
	Mode        os.FileMode               `json:"mode,omitempty"`
	BeforeHash  string                    `json:"before_hash,omitempty"`
	AfterHash   string                    `json:"after_hash,omitempty"`
	Backup      string                    `json:"backup,omitempty"`
	Fragment    string                    `json:"toml_fragment,omitempty"`
	Entries     map[string]map[string]any `json:"entries,omitempty"`
	Strategy    string                    `json:"strategy"`
	Wrapper     string                    `json:"wrapper,omitempty"`
	WrapperHash string                    `json:"wrapper_hash,omitempty"`
}

func digest(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
func pathMap(obj map[string]any, keys []string, create bool) (map[string]any, error) {
	cur := obj
	for _, k := range keys {
		if v, set := cur[k]; set {
			child, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s is not a config object", k)
			}
			cur = child
		} else {
			if !create {
				return nil, nil
			}
			child := map[string]any{}
			cur[k] = child
			cur = child
		}
	}
	return cur, nil
}
func jsonConfig(b []byte) (map[string]any, error) {
	obj := map[string]any{}
	if len(b) == 0 {
		return obj, nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil || !json.Valid(b) {
		return nil, errors.New("expected a JSON object")
	}
	return obj, nil
}
func expandedEntries(m Manifest, base string) (map[string]map[string]any, error) {
	b, e := json.Marshal(m.Attach.Entries)
	if e != nil {
		return nil, e
	}
	b = bytes.ReplaceAll(b, []byte("{{base_url}}"), []byte(base))
	var result map[string]map[string]any
	e = json.Unmarshal(b, &result)
	return result, e
}
func addPatch(state *attachment, b []byte) ([]byte, error) {
	obj := map[string]any{}
	var err error
	if state.Strategy == "toml-patch" {
		if err = toml.Unmarshal(b, &obj); err != nil {
			return nil, err
		}
	} else if obj, err = jsonConfig(b); err != nil {
		return nil, err
	}
	var frag strings.Builder
	for _, key := range sortedKeys(state.Entries) {
		ks := strings.Split(key, ".")
		for _, k := range ks {
			if !slug.MatchString(k) {
				return nil, fmt.Errorf("invalid config key %q", k)
			}
		}
		parent, e := pathMap(obj, ks[:len(ks)-1], true)
		if e != nil {
			return nil, e
		}
		leaf := ks[len(ks)-1]
		if _, exists := parent[leaf]; exists {
			return nil, fmt.Errorf("config entry %s already exists", key)
		}
		value := state.Entries[key]
		parent[leaf] = value
		if state.Strategy == "toml-patch" {
			section, e := toml.Marshal(value)
			if e != nil {
				return nil, e
			}
			fmt.Fprintf(&frag, "\n[%s]\n%s", key, section)
		}
	}
	if state.Strategy == "toml-patch" {
		for k := range state.Settings {
			if _, exists := obj[k]; exists {
				return nil, fmt.Errorf("config setting %s already exists", k)
			}
		}
		prefix, e := toml.Marshal(state.Settings)
		if e != nil {
			return nil, e
		}
		state.Prefix = string(prefix)
		state.Fragment = frag.String()
		out := append(append([]byte(state.Prefix), b...), []byte(state.Fragment)...)
		var verify map[string]any
		if e := toml.Unmarshal(out, &verify); e != nil {
			return nil, e
		}
		return out, nil
	}
	out, e := json.MarshalIndent(obj, "", "  ")
	return append(out, '\n'), e
}
func removePatch(state attachment, b []byte) ([]byte, error) {
	if state.Strategy == "toml-patch" {
		if strings.Count(string(b), state.Fragment) != 1 {
			return nil, errors.New("router TOML section was changed; original config remains in backup")
		}
		out := bytes.Replace(b, []byte(state.Fragment), nil, 1)
		if state.Prefix != "" {
			if strings.Count(string(out), state.Prefix) != 1 {
				return nil, errors.New("router TOML settings changed; backup retained")
			}
			out = bytes.Replace(out, []byte(state.Prefix), nil, 1)
		}
		var check map[string]any
		if e := toml.Unmarshal(out, &check); e != nil {
			return nil, e
		}
		return out, nil
	}
	obj, e := jsonConfig(b)
	if e != nil {
		return nil, e
	}
	for _, k := range sortedKeys(state.Entries) {
		keys := strings.Split(k, ".")
		parent, e := pathMap(obj, keys[:len(keys)-1], false)
		if e != nil {
			return nil, e
		}
		if parent == nil {
			continue
		}
		leaf := keys[len(keys)-1]
		if val, ok := parent[leaf]; ok {
			current, _ := json.Marshal(val)
			expected, _ := json.Marshal(state.Entries[k])
			if !bytes.Equal(current, expected) {
				return nil, fmt.Errorf("entry %s changed after attach; backup retained", k)
			}
			delete(parent, leaf)
		}
	}
	out, e := json.MarshalIndent(obj, "", "  ")
	return append(out, '\n'), e
}
func wrapperPath(home, name string) string {
	p := filepath.Join(home, "bin", "hr-"+name)
	if runtime.GOOS == "windows" {
		p += ".cmd"
	}
	return p
}
func shQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'" }
func wrapperBody(home, exe, name string) []byte {
	if runtime.GOOS == "windows" {
		return []byte("@echo off\r\nset \"HARNESS_ROUTER_HOME=" + strings.ReplaceAll(home, "%", "%%") + "\"\r\n\"" + strings.ReplaceAll(exe, "%", "%%") + "\" run " + name + " -- %*\r\n")
	}
	return []byte("#!/bin/sh\nexport HARNESS_ROUTER_HOME=" + shQuote(home) + "\nexec " + shQuote(exe) + " run " + shQuote(name) + " -- \"$@\"\n")
}
func statePath(home, name string) string {
	return filepath.Join(home, "attachments", name, "state.json")
}
func readState(home, name string) (attachment, error) {
	var s attachment
	b, e := os.ReadFile(statePath(home, name))
	if e == nil {
		e = json.Unmarshal(b, &s)
	}
	return s, e
}
func fileMode(path string) (os.FileMode, error) {
	info, e := os.Lstat(path)
	if e != nil {
		return 0, e
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", path)
	}
	return info.Mode().Perm(), nil
}
func checkState(s attachment) error {
	if s.Wrapper != "" {
		b, e := os.ReadFile(s.Wrapper)
		if e != nil {
			return e
		}
		if digest(b) != s.WrapperHash {
			return fmt.Errorf("wrapper changed: %s", s.Wrapper)
		}
	}
	if s.Path != "" {
		b, e := os.ReadFile(s.Path)
		if e != nil {
			return e
		}
		if digest(b) != s.AfterHash {
			if s.Strategy == "toml-patch" {
				if !bytes.Contains(b, []byte(s.Fragment)) || !bytes.Contains(b, []byte(s.Prefix)) {
					return fmt.Errorf("attached provider missing in %s", s.Path)
				}
			} else {
				obj, e := jsonConfig(b)
				if e != nil {
					return e
				}
				for key, v := range s.Entries {
					ks := strings.Split(key, ".")
					p, e := pathMap(obj, ks[:len(ks)-1], false)
					if e != nil || p == nil {
						return fmt.Errorf("attached provider missing: %s", key)
					}
					a, _ := json.Marshal(p[ks[len(ks)-1]])
					want, _ := json.Marshal(v)
					if !reflect.DeepEqual(a, want) {
						return fmt.Errorf("attached provider changed: %s", key)
					}
				}
			}
		}
	}
	return nil
}

// Refresh only an owned launcher. A retry after a crash between the two
// publishes recognizes the new, locally generated wrapper by its checksum.
func refreshWrapper(home, name, exe string, s *attachment) error {
	if s.Wrapper != wrapperPath(home, name) {
		return errors.New("unexpected launcher path in attachment record")
	}
	current, err := os.ReadFile(s.Wrapper)
	if err != nil {
		return err
	}
	desired := wrapperBody(home, exe, name)
	want, have := digest(desired), digest(current)
	if have != want {
		if have != s.WrapperHash {
			return fmt.Errorf("wrapper changed: %s", s.Wrapper)
		}
		if err := config.Atomic(s.Wrapper, desired, 0700); err != nil {
			return err
		}
	}
	if s.WrapperHash == want {
		return nil
	}
	s.WrapperHash = want
	state, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return config.Atomic(statePath(home, name), state, 0600)
}

func attach(m Manifest, home, exe, base string) error {
	if s, e := readState(home, m.Name); e == nil {
		if m.Attach.Wrapper && s.Wrapper != "" {
			if err := refreshWrapper(home, m.Name, exe, &s); err != nil {
				return err
			}
		}
		if m.Strategy == "wrapper" && s.Wrapper != "" {
			// The gateway attachment may still be in use by an explicitly
			// selected profile. Keep its recovery record and the profile intact.
			return nil
		}
		if e := checkState(s); e != nil {
			return e
		}
		if s.Strategy == m.Strategy {
			return nil
		}
		if e := detach(home, m.Name); e != nil {
			return e
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	s := attachment{Strategy: m.Strategy, Mode: 0600, Settings: m.Attach.Settings}
	dir := filepath.Dir(statePath(home, m.Name))
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	var original, updated, wrapper []byte
	if m.Strategy == "json-patch" || m.Strategy == "toml-patch" {
		p, e := m.path()
		if e != nil {
			return e
		}
		if m.Attach.File != "" {
			p = filepath.Join(filepath.Dir(p), m.Attach.File)
		}
		s.Path = p
		mode, e := fileMode(p)
		if e == nil {
			s.Mode = mode
			s.Existed = true
			original, e = os.ReadFile(p)
			if e != nil {
				return e
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		if e = os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			return e
		}
		s.BeforeHash = digest(original)
		s.Entries, e = expandedEntries(m, base)
		if e != nil {
			return e
		}
		updated, e = addPatch(&s, original)
		if e != nil {
			return e
		}
		s.AfterHash = digest(updated)
		if s.Existed {
			s.Backup = filepath.Join(dir, "before-"+s.BeforeHash)
			if e = config.Atomic(s.Backup, original, 0600); e != nil {
				return e
			}
		}
	}
	if m.Attach.Wrapper {
		s.Wrapper = wrapperPath(home, m.Name)
		wrapper = wrapperBody(home, exe, m.Name)
		s.WrapperHash = digest(wrapper)
		if _, e := os.Lstat(s.Wrapper); e == nil {
			return fmt.Errorf("launcher path occupied: %s", s.Wrapper)
		} else if !os.IsNotExist(e) {
			return e
		}
		if e := os.MkdirAll(filepath.Dir(s.Wrapper), 0700); e != nil {
			return e
		}
	}
	// Publish a recovery journal before the first mutation. detach tolerates
	// both the pre-attach and post-attach image if the process is interrupted.
	state, e := json.MarshalIndent(s, "", "  ")
	if e != nil {
		return e
	}
	if e = config.Atomic(statePath(home, m.Name), state, 0600); e != nil {
		return e
	}
	if s.Path != "" {
		if e = config.Atomic(s.Path, updated, s.Mode); e != nil {
			_ = detach(home, m.Name)
			return e
		}
	}
	if s.Wrapper != "" {
		if e = config.Atomic(s.Wrapper, wrapper, 0700); e != nil {
			_ = detach(home, m.Name)
			return e
		}
	}
	return nil
}
func detach(home, name string) error {
	s, e := readState(home, name)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if s.Wrapper != "" {
		b, e := os.ReadFile(s.Wrapper)
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if e == nil && digest(b) != s.WrapperHash {
			return errors.New("wrapper changed after attach; retaining it")
		}
	}
	if s.Path != "" {
		b, e := os.ReadFile(s.Path)
		if os.IsNotExist(e) && !s.Existed {
			e = nil
		} else if e != nil {
			return e
		}
		hash := digest(b)
		switch {
		case hash == s.BeforeHash: // An interrupted attach or detach already restored this file.
		case hash == s.AfterHash:
			if s.Existed {
				b, e = os.ReadFile(s.Backup)
				if e != nil {
					return e
				}
				if digest(b) != s.BeforeHash {
					return errors.New("backup checksum mismatch")
				}
				e = config.Atomic(s.Path, b, s.Mode)
			} else {
				e = os.Remove(s.Path)
			}
		default:
			var edited []byte
			edited, e = removePatch(s, b)
			if e == nil {
				e = config.Atomic(s.Path, edited, s.Mode)
			}
		}
		if e != nil {
			return e
		}
	}
	if s.Wrapper != "" {
		if e = os.Remove(s.Wrapper); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	return os.Remove(statePath(home, name))
}
