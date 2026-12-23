//go:build linux && (amd64 || arm64)

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// seccomp_data offsets: nr at 0, arch at 4, args at 16. On these
// little-endian architectures the low 32 bits of args[0] are at 16.
const (
	offNr   = 0
	offArch = 4
	offArg0 = 16

	x32Bit = 0x40000000 // __X32_SYSCALL_BIT
)

func auditArch() uint32 {
	if runtime.GOARCH == "amd64" {
		return unix.AUDIT_ARCH_X86_64
	}
	return unix.AUDIT_ARCH_AARCH64
}

func checkPlatform(c *config) error {
	// A spec that names files runs only where Landlock can enforce them.
	if err := checkLandlock(c); err != nil {
		return err
	}
	// PR_GET_SECCOMP fails with EINVAL when the kernel lacks seccomp.
	if _, err := unix.PrctlRetInt(unix.PR_GET_SECCOMP, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("%w: seccomp: %v", ErrUnavailable, err)
	}
	return nil
}

// program assembles a BPF program with forward jumps to named labels.
type program struct {
	ins    []unix.SockFilter
	labels map[string]int
	jumps  map[int][2]string // instruction index -> true and false labels
}

func (p *program) stmt(code uint16, k uint32) {
	p.ins = append(p.ins, unix.SockFilter{Code: code, K: k})
}

// jump appends a conditional jump; an empty label means the next instruction.
func (p *program) jump(code uint16, k uint32, jt, jf string) {
	p.jumps[len(p.ins)] = [2]string{jt, jf}
	p.ins = append(p.ins, unix.SockFilter{Code: code, K: k})
}

func (p *program) label(name string) { p.labels[name] = len(p.ins) }

func (p *program) assemble() ([]unix.SockFilter, error) {
	for i, j := range p.jumps {
		for n, name := range j {
			if name == "" {
				continue
			}
			to, ok := p.labels[name]
			if !ok || to <= i || to-i-1 > 255 {
				return nil, fmt.Errorf("bad jump to %q", name)
			}
			if n == 0 {
				p.ins[i].Jt = uint8(to - i - 1)
			} else {
				p.ins[i].Jf = uint8(to - i - 1)
			}
		}
	}
	return p.ins, nil
}

// buildFilter returns the seccomp program. It kills a process on another
// architecture (or, on amd64, an x32 call), answers EPERM for sockets other
// than AF_INET and AF_INET6 (all sockets with denyNetwork) and for
// cross-process access, and ENOSYS for io_uring.
func buildFilter(denyNetwork bool) ([]unix.SockFilter, error) {
	const (
		ld   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jset = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
	)
	p := &program{labels: map[string]int{}, jumps: map[int][2]string{}}
	p.stmt(ld, offArch)
	p.jump(jeq, auditArch(), "", "kill")
	p.stmt(ld, offNr)
	if runtime.GOARCH == "amd64" {
		p.jump(jset, x32Bit, "kill", "")
	}
	p.jump(jeq, unix.SYS_SOCKET, "socket", "")
	for _, nr := range []uint32{unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_PIDFD_GETFD, unix.SYS_KCMP} {
		p.jump(jeq, nr, "eperm", "")
	}
	for _, nr := range []uint32{unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER} {
		p.jump(jeq, nr, "enosys", "")
	}
	p.stmt(ret, unix.SECCOMP_RET_ALLOW)

	p.label("socket")
	if !denyNetwork {
		p.stmt(ld, offArg0)
		p.jump(jeq, unix.AF_INET, "allow", "")
		p.jump(jeq, unix.AF_INET6, "allow", "")
	}
	p.label("eperm")
	p.stmt(ret, unix.SECCOMP_RET_ERRNO|uint32(unix.EPERM))
	p.label("enosys")
	p.stmt(ret, unix.SECCOMP_RET_ERRNO|uint32(unix.ENOSYS))
	p.label("kill")
	p.stmt(ret, unix.SECCOMP_RET_KILL_PROCESS)
	p.label("allow")
	p.stmt(ret, unix.SECCOMP_RET_ALLOW)
	return p.assemble()
}

// installFilter sets no_new_privs and installs the filter on every thread.
// The calling goroutine is locked to its thread, which later calls execve.
func installFilter(denyNetwork bool) error {
	filter, err := buildFilter(denyNetwork)
	if err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	r1, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(filter)
	if errno != 0 {
		return fmt.Errorf("seccomp: %w", errno)
	}
	if r1 != 0 {
		// With TSYNC a positive result names a thread that could not sync.
		return fmt.Errorf("seccomp: thread %d could not synchronize", r1)
	}
	return nil
}

// execConfined applies Landlock, then installs the filter, sets the limits
// last and replaces the shim with the target.
func execConfined(c *config, argv []string) error {
	if err := applyLandlock(c); err != nil {
		return err
	}
	if err := installFilter(c.DenyNetwork); err != nil {
		return err
	}
	if err := setLimits(c.Limits); err != nil {
		return err
	}
	err := syscall.Exec(c.Target, argv, os.Environ())
	return errors.Join(fmt.Errorf("exec %s", c.Target), err)
}
