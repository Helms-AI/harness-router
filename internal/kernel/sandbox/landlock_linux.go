//go:build linux && (amd64 || arm64)

package sandbox

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// minLandlockABI is the oldest Landlock ABI the sandbox accepts. Below ABI 3
// Landlock cannot deny truncate(2), so a plugin could empty any file it may
// only read. That is weaker than the spec asks for, so it fails closed.
const minLandlockABI = 3

// landlockABI reports the running kernel's Landlock ABI version. Tests
// replace it to fake a missing Landlock; the shim never reads a fake.
var landlockABI = probeLandlockABI

func probeLandlockABI() (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0, errno
	}
	return int(r), nil
}

// Rights a rule grants. A rule only ever grants rights the ruleset handles,
// and a rule on a file only rights that apply to files.
const (
	fileAccess = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_IOCTL_DEV

	readAccess = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	execAccess = readAccess | unix.LANDLOCK_ACCESS_FS_EXECUTE
	// writeAccess never includes MAKE_CHAR, MAKE_BLOCK or MAKE_SOCK.
	writeAccess = readAccess | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
)

// handledAccess returns every file system right the given ABI knows. The
// ruleset handles all of them, so anything no rule grants is denied.
func handledAccess(abi int) uint64 {
	h := uint64(unix.LANDLOCK_ACCESS_FS_MAKE_SYM<<1 - 1) // ABI 1: EXECUTE through MAKE_SYM
	if abi >= 2 {
		h |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		h |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 5 {
		h |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	return h
}

// linuxSystemRead is the fixed system read list. It matches the Linux system
// list in internal/sessions/confinement.go plus the read-only device files,
// and adds nothing from the home directory. A missing entry is skipped.
var linuxSystemRead = []string{
	"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib64", "/usr/libexec", "/usr/share",
	"/bin", "/sbin", "/lib", "/lib64",
	"/etc/ssl/certs", "/etc/pki", "/etc/hosts", "/etc/resolv.conf", "/etc/nsswitch.conf",
	"/etc/localtime", "/etc/passwd", "/etc/group", "/etc/os-release", "/etc/ld.so.cache",
	"/etc/machine-id",
	"/dev/null", "/dev/zero", "/dev/random", "/dev/urandom",
}

// usesLandlock reports whether a config names files. Only then does the shim
// apply Landlock, and only then is a missing Landlock an error.
func usesLandlock(c *config) bool {
	return len(c.Read)+len(c.Write)+len(c.Exec) > 0
}

// checkLandlock fails with ErrUnavailable when a config names files and the
// kernel cannot enforce them.
func checkLandlock(c *config) error {
	if !usesLandlock(c) {
		return nil
	}
	_, err := usableLandlockABI()
	return err
}

func usableLandlockABI() (int, error) {
	abi, err := landlockABI()
	if err != nil {
		return 0, fmt.Errorf("%w: Landlock: %v", ErrUnavailable, err)
	}
	if abi < minLandlockABI {
		return 0, fmt.Errorf("%w: Landlock ABI %d is older than %d", ErrUnavailable, abi, minLandlockABI)
	}
	return abi, nil
}

type landlockRule struct {
	path   string
	access uint64
}

// landlockRules lists every rule for a config. Every path is already
// resolved, except the system paths, /proc/<pid> and ELF interpreters, which
// are resolved here. The shim keeps its process ID across exec, so
// /proc/<pid> is the target's own directory.
func landlockRules(c *config) ([]landlockRule, error) {
	var rules []landlockRule
	for _, p := range linuxSystemRead {
		r, err := filepath.EvalSymlinks(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("system path %s: %w", p, err)
		}
		rules = append(rules, landlockRule{r, readAccess})
	}
	rules = append(rules, landlockRule{"/proc/" + strconv.Itoa(os.Getpid()), readAccess})
	for _, p := range c.Read {
		rules = append(rules, landlockRule{p, readAccess})
	}
	for _, p := range c.Write {
		rules = append(rules, landlockRule{p, writeAccess})
	}
	for _, p := range append([]string{c.Target, c.Router}, c.Exec...) {
		rules = append(rules, landlockRule{p, execAccess})
		interp, err := elfInterpreter(p)
		if err != nil {
			return nil, err
		}
		if interp != "" {
			rules = append(rules, landlockRule{interp, execAccess})
		}
	}
	return rules, nil
}

// elfInterpreter returns the resolved dynamic loader that the kernel opens to
// run an ELF executable, or "" for a directory, a script or a static binary.
// The kernel needs the execute right on the loader. Only a file named like a
// loader (ld-*.so*) is accepted, so a target cannot name an arbitrary program
// as its interpreter to gain the right to run it.
func elfInterpreter(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return "", nil
	}
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil || !bytes.Equal(magic, []byte(elf.ELFMAG)) {
		return "", nil
	}
	ef, err := elf.NewFile(f)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	for _, prog := range ef.Progs {
		if prog.Type != elf.PT_INTERP {
			continue
		}
		b, err := io.ReadAll(prog.Open())
		if err != nil {
			return "", fmt.Errorf("%s: interpreter: %w", path, err)
		}
		name := strings.TrimRight(string(b), "\x00")
		if err := checkPath(name); err != nil {
			return "", fmt.Errorf("%s: interpreter: %w", path, err)
		}
		r, err := filepath.EvalSymlinks(name)
		if err != nil {
			return "", fmt.Errorf("%s: interpreter: %w", path, err)
		}
		if base := filepath.Base(r); !strings.HasPrefix(base, "ld-") || !strings.Contains(base, ".so") {
			return "", fmt.Errorf("%s: unexpected ELF interpreter %s", path, r)
		}
		return r, nil
	}
	return "", nil
}

// applyLandlock restricts the calling thread, which later calls execve, to
// the config's files. A config without files gets no Landlock domain. Any
// failure is returned, so the target never starts with weaker rules.
func applyLandlock(c *config) error {
	if !usesLandlock(c) {
		return nil
	}
	abi, err := usableLandlockABI()
	if err != nil {
		return err
	}
	rules, err := landlockRules(c)
	if err != nil {
		return fmt.Errorf("landlock: %w", err)
	}
	handled := handledAccess(abi)
	attr := unix.LandlockRulesetAttr{Access_fs: handled}
	if abi >= 6 {
		// Neither abstract Unix sockets nor signals reach outside the domain.
		attr.Scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | unix.LANDLOCK_SCOPE_SIGNAL
	}
	r, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("landlock: create ruleset: %w", errno)
	}
	ruleset := int(r)
	defer unix.Close(ruleset)
	for _, rule := range rules {
		if err := addLandlockRule(ruleset, rule, handled); err != nil {
			return fmt.Errorf("landlock: %s: %w", rule.path, err)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("landlock: restrict self: %w", errno)
	}
	return nil
}

func addLandlockRule(ruleset int, rule landlockRule, handled uint64) error {
	fd, err := unix.Open(rule.path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	access := rule.access & handled
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		access &= fileAccess
	}
	if access == 0 {
		return errors.New("no right to grant")
	}
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
