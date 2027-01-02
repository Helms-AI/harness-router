//go:build linux && (amd64 || arm64)

package sandbox

import (
	"os"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	platformActions["io_uring"] = func() error {
		// A nil params pointer fails with EFAULT when the kernel handles the call.
		_, _, e := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, 0, 0)
		return errnoOrNil(e)
	}
	platformActions["ptrace"] = func() error {
		// An unknown request against pid 0 fails with ESRCH in the kernel; only
		// the filter answers EPERM.
		_, _, e := unix.Syscall6(unix.SYS_PTRACE, 0xffff, 0, 0, 0, 0, 0)
		return errnoOrNil(e)
	}
	platformActions["process_vm_readv"] = func() error {
		// Reading this process's own memory succeeds without the filter.
		var src, dst [8]byte
		src[0] = 1
		local := []unix.Iovec{{Base: &dst[0]}}
		local[0].SetLen(len(dst))
		remote := []unix.RemoteIovec{{Base: uintptr(unsafe.Pointer(&src[0])), Len: len(src)}}
		_, err := unix.ProcessVMReadv(os.Getpid(), local, remote, 0)
		runtime.KeepAlive(&src)
		return err
	}
	platformActions["process_vm_writev"] = func() error {
		var src, dst [8]byte
		local := []unix.Iovec{{Base: &src[0]}}
		local[0].SetLen(len(src))
		remote := []unix.RemoteIovec{{Base: uintptr(unsafe.Pointer(&dst[0])), Len: len(dst)}}
		_, err := unix.ProcessVMWritev(os.Getpid(), local, remote, 0)
		runtime.KeepAlive(&dst)
		return err
	}
	platformActions["pidfd_getfd"] = func() error {
		// Taking a copy of this process's own stdin succeeds without the filter.
		pidfd, err := unix.PidfdOpen(os.Getpid(), 0)
		if err != nil {
			return err
		}
		defer unix.Close(pidfd)
		fd, err := unix.PidfdGetfd(pidfd, 0, 0)
		if err == nil {
			unix.Close(fd)
		}
		return err
	}
	platformActions["kcmp"] = func() error {
		// Comparing this process's stdin with itself (KCMP_FILE) succeeds
		// without the filter.
		pid := uintptr(os.Getpid())
		_, _, e := unix.Syscall6(unix.SYS_KCMP, pid, pid, 0, 0, 0, 0)
		return errnoOrNil(e)
	}
	platformActions["x32"] = func() error {
		// getpid with the x32 bit set. The filter kills the process.
		_, _, e := unix.RawSyscall(unix.SYS_GETPID|0x40000000, 0, 0, 0)
		return errnoOrNil(e)
	}
}

func errnoOrNil(e syscall.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

// native runs an action in this unconfined test process, to show that the
// filter, not the kernel, produced the error under the sandbox.
func native(t *testing.T, action string) string {
	t.Helper()
	return outcome(helperAction(action))
}

func TestShimDeniesSocket(t *testing.T) {
	eperm := errnoOutcome(syscall.EPERM)

	t.Run("deny network", func(t *testing.T) {
		spec := helperSpec(t, "socket:inet", "socket:inet6", "socket:unix", "io_uring", "socketpair", "pipe")
		spec.DenyNetwork = true
		r := run(t, spec)
		m := r.results()
		t.Logf("outcomes: %v", m)
		for _, a := range []string{"socket:inet", "socket:inet6", "socket:unix"} {
			if m[a] != eperm {
				t.Errorf("%s = %q, want EPERM; stderr %q", a, m[a], r.stderr)
			}
		}
		for _, a := range []string{"socketpair", "pipe"} {
			if m[a] != "ok" {
				t.Errorf("%s = %q, want ok; stderr %q", a, m[a], r.stderr)
			}
		}
		enosys := errnoOutcome(syscall.ENOSYS)
		if n := native(t, "io_uring"); n == enosys {
			t.Logf("io_uring_setup already fails with ENOSYS on this kernel; the filter's answer cannot be told apart")
		} else if m["io_uring"] != enosys {
			t.Errorf("io_uring = %q, want ENOSYS (native %q)", m["io_uring"], n)
		}
	})

	t.Run("allow network", func(t *testing.T) {
		r := run(t, helperSpec(t, "socket:inet", "socket:inet6", "socket:unix", "socketpair"))
		m := r.results()
		if m["socket:inet"] != "ok" {
			t.Errorf("socket:inet = %q, want ok; stderr %q", m["socket:inet"], r.stderr)
		}
		if m["socket:inet6"] == eperm {
			t.Errorf("socket:inet6 = EPERM, want allowed")
		}
		if m["socket:unix"] != eperm {
			t.Errorf("socket:unix = %q, want EPERM", m["socket:unix"])
		}
		if m["socketpair"] != "ok" {
			t.Errorf("socketpair = %q, want ok", m["socketpair"])
		}
	})
}

func TestShimDeniesProcessAccess(t *testing.T) {
	actions := []string{"ptrace", "process_vm_readv", "process_vm_writev", "pidfd_getfd", "kcmp"}
	r := run(t, helperSpec(t, actions...))
	m := r.results()
	t.Logf("outcomes: %v", m)
	eperm := errnoOutcome(syscall.EPERM)
	for _, a := range actions {
		n := native(t, a)
		if n == eperm {
			// A container's own seccomp profile can already deny the call.
			t.Logf("%s already fails with EPERM outside the sandbox here; the filter's answer cannot be told apart", a)
		} else if a != "ptrace" && n != "ok" {
			// The kernel lacks this call (for example kcmp without
			// CONFIG_CHECKPOINT_RESTORE). The filter still answers first.
			t.Logf("%s fails natively with %s; checking only the filter's EPERM", a, n)
		}
		if m[a] != eperm {
			t.Errorf("%s = %q, want EPERM (native %q); stderr %q", a, m[a], n, r.stderr)
		}
	}

	if runtime.GOARCH == "amd64" {
		t.Run("x32", func(t *testing.T) {
			r := run(t, helperSpec(t, "x32"))
			ws, ok := r.state.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGSYS {
				t.Fatalf("an x32 system call did not kill the process: %v %q", r.state, r.stdout)
			}
		})
	}
}
