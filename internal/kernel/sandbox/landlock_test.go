//go:build linux && (amd64 || arm64)

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// resolvedTempDir returns a temporary directory resolved as Command resolves
// paths.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func writeMarker(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// requireLandlock returns the running kernel's Landlock ABI. Off CI it skips
// where Landlock is missing; on CI a missing Landlock fails the test.
func requireLandlock(t *testing.T) int {
	t.Helper()
	abi, err := landlockABI()
	if err == nil && abi >= minLandlockABI {
		return abi
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("Landlock is unusable on a CI runner: ABI %d, %v", abi, err)
	}
	t.Skipf("Landlock is unusable on this machine: ABI %d, %v", abi, err)
	return 0
}

func TestLandlockReadsOnlyListed(t *testing.T) {
	requireLandlock(t)
	dir := resolvedTempDir(t)
	listed := filepath.Join(dir, "listed", "file")
	outside := filepath.Join(dir, "outside", "file")
	writeMarker(t, listed, "x")
	writeMarker(t, outside, "x")

	spec := helperSpec(t, "read:"+listed, "read:"+outside)
	spec.Files = Files{Read: []string{filepath.Dir(listed)}, Write: []string{"/dev/null"}}
	r := run(t, spec)
	if !r.state.Success() {
		t.Fatalf("helper failed: %v %q", r.state, r.stderr)
	}
	m := r.results()
	t.Logf("outcomes: %v", m)
	if m["read:"+listed] != "ok" {
		t.Errorf("a listed file is unreadable: %q", m["read:"+listed])
	}
	if n := native(t, "read:"+outside); n != "ok" {
		t.Fatalf("the unlisted marker is unreadable even outside the sandbox: %q", n)
	}
	if got := m["read:"+outside]; got != errnoOutcome(syscall.EACCES) {
		t.Errorf("read of an unlisted marker = %q, want EACCES from Landlock", got)
	}
}

func TestLandlockWritesOnlyScratch(t *testing.T) {
	requireLandlock(t)
	truncate, err := exec.LookPath("truncate")
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	dir := resolvedTempDir(t)
	scratch := filepath.Join(dir, "scratch")
	other := filepath.Join(dir, "other")
	readable := filepath.Join(dir, "readonly", "file")
	for _, d := range []string{scratch, other} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeMarker(t, readable, "keep")

	script := `
echo x > "$1/new" && echo write.scratch=ok
"$4" -s 0 "$1/new" && echo truncate.scratch=ok
echo x > /dev/null && echo write.devnull=ok
echo x > "$2/new" || echo write.other=denied
echo x >> "$3" || echo append.readonly=denied
"$4" -s 0 "$3" || echo truncate.readonly=denied
`
	spec := Spec{
		Argv: []string{"/bin/sh", "-c", script, "sh", scratch, other, readable, truncate},
		Files: Files{
			Read:  []string{filepath.Dir(readable)},
			Write: []string{scratch, "/dev/null"},
			Exec:  []string{"/bin/sh", truncate},
		},
	}
	r := run(t, spec)
	m := r.results()
	t.Logf("outcomes: %v; stderr %q", m, r.stderr)
	for _, k := range []string{"write.scratch", "truncate.scratch", "write.devnull"} {
		if m[k] != "ok" {
			t.Errorf("%s = %q, want ok", k, m[k])
		}
	}
	for _, k := range []string{"write.other", "append.readonly", "truncate.readonly"} {
		if m[k] != "denied" {
			t.Errorf("%s = %q, want denied", k, m[k])
		}
	}
	if _, err := os.Stat(filepath.Join(other, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file appeared outside the scratch directory: %v", err)
	}
	if b, err := os.ReadFile(readable); err != nil || string(b) != "keep" {
		t.Errorf("a read-only file changed: %q %v", b, err)
	}
}

func TestLandlockExecOnlyListed(t *testing.T) {
	requireLandlock(t)
	if n := native(t, "exec:/bin/sh"); n != "ok" {
		t.Fatalf("/bin/sh does not start outside the sandbox: %q", n)
	}

	unlisted := helperSpec(t, "exec:/bin/sh")
	unlisted.Files = Files{Write: []string{"/dev/null"}}
	r := run(t, unlisted)
	if got := r.results()["exec:/bin/sh"]; got != errnoOutcome(syscall.EACCES) {
		t.Errorf("unlisted exec of /bin/sh = %q, want EACCES; stderr %q", got, r.stderr)
	}

	listed := helperSpec(t, "exec:/bin/sh")
	listed.Files = Files{Write: []string{"/dev/null"}, Exec: []string{"/bin/sh"}}
	r = run(t, listed)
	if got := r.results()["exec:/bin/sh"]; got != "ok" {
		t.Errorf("listed exec of /bin/sh = %q, want ok; stderr %q", got, r.stderr)
	}
}

func TestLandlockScopedSignal(t *testing.T) {
	abi := requireLandlock(t)
	if abi < 6 {
		t.Logf("Landlock ABI %d is below 6: this kernel cannot scope signals, so none is set", abi)
		return
	}
	// Control: without Files there is no Landlock domain, so the signal goes through.
	if got := run(t, helperSpec(t, "signal-parent")).results()["signal-parent"]; got != "ok" {
		t.Fatalf("signal-parent without Landlock = %q, want ok", got)
	}
	spec := helperSpec(t, "signal-parent")
	spec.Files = Files{Write: []string{"/dev/null"}}
	r := run(t, spec)
	if got := r.results()["signal-parent"]; got != errnoOutcome(syscall.EPERM) {
		t.Errorf("signal-parent under Landlock ABI %d = %q, want EPERM; stderr %q", abi, got, r.stderr)
	}
}

func TestLandlockMissingFailsClosed(t *testing.T) {
	real := landlockABI
	t.Cleanup(func() { landlockABI = real })
	spec := Spec{Argv: []string{"/bin/echo"}, Files: Files{Read: []string{"/etc"}}}
	for name, fake := range map[string]func() (int, error){
		"no syscall": func() (int, error) { return 0, syscall.ENOSYS },
		"disabled":   func() (int, error) { return 0, syscall.EOPNOTSUPP },
		"abi 1":      func() (int, error) { return 1, nil },
		"abi 2":      func() (int, error) { return 2, nil },
		"nonsense":   func() (int, error) { return -1, nil },
		"zero":       func() (int, error) { return 0, nil },
	} {
		landlockABI = fake
		if _, err := Command(spec); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: Command = %v, want ErrUnavailable", name, err)
		}
	}
}

func TestLandlockHandlesKernelRights(t *testing.T) {
	known := uint64(0)
	for abi := 1; abi <= 9; abi++ {
		h := handledAccess(abi)
		if h&known != known {
			t.Errorf("ABI %d handles fewer rights than an older ABI: %#x < %#x", abi, h, known)
		}
		known = h
		for name, want := range map[string]uint64{"read": readAccess, "write": writeAccess, "exec": execAccess} {
			if want&h == 0 {
				t.Errorf("ABI %d: %s grants nothing", abi, name)
			}
		}
	}
	if h := handledAccess(3); h&unix.LANDLOCK_ACCESS_FS_TRUNCATE == 0 {
		t.Errorf("ABI 3 does not handle truncate: %#x", h)
	}
	if h := handledAccess(4); h&unix.LANDLOCK_ACCESS_FS_IOCTL_DEV != 0 {
		t.Errorf("ABI 4 handles ioctl_dev, which it does not know: %#x", h)
	}
}
