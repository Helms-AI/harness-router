package spi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var (
	contractIDRE = regexp.MustCompile(`^(?:(?:@[a-z0-9][a-z0-9-]{0,38}|local|[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+)/)?[a-z][a-z0-9-]{1,62}@(?:[1-9][0-9]*|0\.(?:0|[1-9][0-9]*))$`)
	providerIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// EnvLookup resolves environment variables (defaults to os.LookupEnv when nil).
type EnvLookup func(key string) (string, bool)

// PathResolver resolves XDG-compliant Harness SPI directories and descriptor permissions.
type PathResolver struct {
	lookup EnvLookup
}

// NewPathResolver constructs a PathResolver backed by lookup (or os.LookupEnv if nil).
func NewPathResolver(lookup EnvLookup) *PathResolver {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return &PathResolver{lookup: lookup}
}

func (r *PathResolver) env(key string) (string, bool) {
	if r == nil || r.lookup == nil {
		return os.LookupEnv(key)
	}
	return r.lookup(key)
}

// IsValidContractID reports whether id matches the Option C Harness SPI contract ID grammar.
func IsValidContractID(id string) bool {
	return contractIDRE.MatchString(id)
}

// IsValidProviderID reports whether id is a safe kebab/dot/underscore provider identifier.
func IsValidProviderID(id string) bool {
	return providerIDRE.MatchString(id) && !strings.Contains(id, "..")
}

// ContractSlug converts a contract ID into its filesystem directory name (replacing '/' with '__').
func ContractSlug(contractID string) (string, error) {
	if !IsValidContractID(contractID) {
		return "", fmt.Errorf("invalid harness SPI contract ID %q", contractID)
	}
	return strings.ReplaceAll(contractID, "/", "__"), nil
}

// HomeDir returns the resolved user home directory.
func (r *PathResolver) HomeDir() string {
	if v, ok := r.env("HOME"); ok && strings.TrimSpace(v) != "" {
		return filepath.Clean(strings.TrimSpace(v))
	}
	if v, ok := r.env("USERPROFILE"); ok && strings.TrimSpace(v) != "" {
		return filepath.Clean(strings.TrimSpace(v))
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Clean(h)
}

// SPIHome resolves the active Harness SPI root directory.
func (r *PathResolver) SPIHome() string {
	if v, ok := r.env("HARNESS_SPI_HOME"); ok && strings.TrimSpace(v) != "" {
		return filepath.Clean(strings.TrimSpace(v))
	}
	if v, ok := r.env("XDG_CONFIG_HOME"); ok && strings.TrimSpace(v) != "" {
		return filepath.Join(filepath.Clean(strings.TrimSpace(v)), "harness-spi")
	}
	if runtime.GOOS == "windows" {
		if v, ok := r.env("LOCALAPPDATA"); ok && strings.TrimSpace(v) != "" {
			return filepath.Join(filepath.Clean(strings.TrimSpace(v)), "harness-spi")
		}
	}
	return filepath.Join(r.HomeDir(), ".config", "harness-spi")
}

// ProvidersDir returns the provider descriptors directory for contractID.
func (r *PathResolver) ProvidersDir(contractID string) (string, error) {
	slug, err := ContractSlug(contractID)
	if err != nil {
		return "", err
	}
	return filepath.Join(r.SPIHome(), "contracts", slug, "providers"), nil
}

// CheckDescriptorPermissions checks that descriptors are regular files without group or world write access on Unix.
func CheckDescriptorPermissions(filePath string) error {
	if filePath == "" {
		return errors.New("descriptor-missing")
	}
	if runtime.GOOS == "windows" {
		st, err := os.Stat(filePath)
		if err != nil || st.IsDir() {
			return errors.New("descriptor-missing")
		}
		return nil
	}
	st, err := os.Lstat(filePath)
	if err != nil {
		return errors.New("descriptor-missing")
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid-permissions: symlink descriptor rejected")
	}
	if !st.Mode().IsRegular() {
		return errors.New("invalid-permissions: non-regular descriptor rejected")
	}
	if st.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("invalid-permissions: group/world writable mode 0%o", st.Mode().Perm())
	}
	return nil
}

// WriteJSONAtomic writes value as formatted JSON atomically with 0700 dir / 0600 file permissions.
func WriteJSONAtomic[T any](filePath string, value T) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, 0700)
	}
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	tmp := fmt.Sprintf("%s.%d.%d.tmp", filePath, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, payload, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(filePath, 0600)
	}
	return nil
}
