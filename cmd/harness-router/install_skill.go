package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	bundle "github.com/Helms-AI/harness-router"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/service"
)

func installSkill(args []string) error {
	options := flag.NewFlagSet("install-skill", flag.ContinueOnError)
	path := options.String("dir", "", "parent skills directory")
	if err := options.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*path = filepath.Join(home, ".agents", "skills")
	}
	dest := filepath.Join(*path, "harness-router")
	if err := os.MkdirAll(dest, 0700); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return service.WithFileLock(context.Background(), filepath.Join(dest, ".install.lock"), func() error {
		if err := writeSkillResources(dest); err != nil {
			return err
		}
		target := runtime.GOOS + "-" + runtime.GOARCH
		name := "harness-router"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		digest, err := copySkillBinary(exe, filepath.Join(dest, "bin", target), name)
		if err != nil {
			return err
		}
		vendor := filepath.Join(dest, "vendor")
		if err := os.MkdirAll(vendor, 0700); err != nil {
			return err
		}
		manifest := filepath.Join(vendor, "checksums.json")
		pins := make(map[string]string)
		if raw, err := os.ReadFile(manifest); err == nil {
			if err := json.Unmarshal(raw, &pins); err != nil {
				return fmt.Errorf("installed skill checksums: %w", err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if pins == nil {
			pins = make(map[string]string)
		}
		pins[target] = digest
		raw, err := json.MarshalIndent(pins, "", "  ")
		if err != nil {
			return err
		}
		return config.Atomic(manifest, append(raw, '\n'), 0600)
	})
}

func writeSkillResources(dest string) error {
	return fs.WalkDir(bundle.Portable, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out := strings.TrimPrefix(p, "skills/harness-router/")
		target := filepath.Join(dest, filepath.FromSlash(out))
		data, err := bundle.Portable.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		mode := os.FileMode(0600)
		if strings.HasSuffix(p, ".sh") {
			mode = 0700
		}
		info, err := os.Lstat(target)
		switch {
		case err == nil:
			if !info.Mode().IsRegular() {
				return fmt.Errorf("skill resource %s is not a regular file", target)
			}
			old, err := os.ReadFile(target)
			if err != nil {
				return err
			}
			if bytes.Equal(old, data) {
				return os.Chmod(target, mode)
			}
			if err := config.Atomic(target+".bak", old, 0600); err != nil {
				return err
			}
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		return config.Atomic(target, data, mode)
	})
}

// Publish immutable executable contents before atomically switching the checksum pin.
// A cached binary from a prior install may still be running during an upgrade.
func copySkillBinary(source, dir, name string) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	input, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer input.Close()
	tmp, err := os.CreateTemp(dir, ".native-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	sum := sha256.New()
	if _, err = io.Copy(io.MultiWriter(tmp, sum), input); err == nil {
		err = tmp.Chmod(0700)
	}
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	versionDir := filepath.Join(dir, digest)
	if err := os.MkdirAll(versionDir, 0700); err != nil {
		return "", err
	}
	target := filepath.Join(versionDir, name)
	if prior, err := os.Open(target); err == nil {
		sum.Reset()
		_, readErr := io.Copy(sum, prior)
		prior.Close()
		if readErr != nil {
			return "", readErr
		}
		if hex.EncodeToString(sum.Sum(nil)) == digest {
			return digest, os.Chmod(target, 0700)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return "", err
	}
	return digest, nil
}
