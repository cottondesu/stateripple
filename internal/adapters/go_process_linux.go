//go:build linux && !android

package adapters

import (
	"errors"
	"runtime"
	"syscall"
	"unsafe"
)

// siginfoCodePidOffsets returns the byte offsets of si_code and si_pid in a
// linux siginfo_t reported by waitid, for the current GOARCH (F03-IR-02).
// The layouts differ by ABI:
//
//   - Generic layouts share the three-int32 header (si_signo, si_errno,
//     si_code) and differ only in alignment of the payload union: on 64-bit
//     ABIs clock_t (long) forces 8-byte alignment, so si_code sits at 8 and
//     si_pid at 16; on 32-bit ABIs everything is 4-byte aligned, so si_code
//     sits at 8 and si_pid at 12 (offset 16 is si_uid there — reading 16 on
//     a 32-bit kernel under uid 0 misreads uid 0 as a live pid).
//   - MIPS ABIs swap si_errno and si_code in the header (MIPS heritage), so
//     si_code sits at 4; si_pid then sits at 12 (o32) or 16 (n64, 8-byte
//     aligned).
//
// The runtime targets of this package (linux/arm64, linux/amd64) use the
// default (8, 16); every other linux GOARCH gets its ABI-correct offsets so
// a future port cannot silently misread siginfo.
func siginfoCodePidOffsets() (codeOff, pidOff uintptr) {
	switch runtime.GOARCH {
	case "mips", "mipsle":
		return 4, 12
	case "mips64", "mips64le", "mips64p32le":
		return 4, 16
	case "386", "arm", "armbe", "m68k", "ppc", "riscv", "sh", "shbe", "sparc":
		return 8, 12
	default: // amd64, arm64, loong64, ppc64, ppc64le, riscv64, s390x, sparc64
		return 8, 16
	}
}

// pollGoExit performs a non-reaping, non-blocking terminal-state observation
// of the direct child pid (waitid WNOWAIT|WNOHANG). It returns whether a
// terminal exit event (CLD_EXITED, CLD_KILLED, CLD_DUMPED) is available.
// It never collects the child and never waits.
func pollGoExit(pid int) (terminal bool, err error) {
	codeOff, pidOff := siginfoCodePidOffsets()
	for attempt := 0; attempt < 4; attempt++ {
		var info [16]uint64
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, 1 /*P_PID*/, uintptr(pid), uintptr(unsafe.Pointer(&info)), uintptr(syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG), 0, 0)
		runtime.KeepAlive(&info)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return false, errno
		}
		code := *(*int32)(unsafe.Add(unsafe.Pointer(&info), codeOff))
		siPid := *(*int32)(unsafe.Add(unsafe.Pointer(&info), pidOff)) // ABI-dependent, see siginfoCodePidOffsets
		if siPid == 0 {
			return false, nil // no terminal state pending
		}
		switch code {
		case 1, 2, 3: // CLD_EXITED, CLD_KILLED, CLD_DUMPED
			return true, nil
		default:
			// Stopped/trapped/continued events are not terminal exits;
			// keep polling.
			return false, nil
		}
	}
	return false, syscall.EINTR
}

// resetSignalDefault restores sig's disposition to SIG_DFL with an empty
// mask and unblocks it, so a self-directed kill is delivered natively instead
// of being intercepted by a Go runtime handler (F03-IR-06). It is used only
// on the supervisor's mirror-exit path, immediately before self-termination;
// an error is reported but the caller proceeds with the kill regardless —
// the mirror is best effort and the parent classifies from the COMPLETE
// frame. linux's rt_sigaction takes sigsetsize 8 (sigset_t as 64-bit); the
// mask argument of rt_sigprocmask is a pointer to that 64-bit set.
func resetSignalDefault(sig syscall.Signal) error {
	var act struct {
		handler  uintptr
		flags    uint64
		restorer uintptr
		mask     uint64
	}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&act)), 0, 8, 0, 0); errno != 0 {
		return errno
	}
	set := [2]uint64{1 << (sig - 1), 0}
	var old [2]uint64
	// SIG_UNBLOCK is 0x1 on every linux ABI; Go's frozen syscall package
	// does not export the constant (it exists on some other systems), so
	// the literal is used, matching the kernel's uapi asm-generic/signal.h.
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK, 1 /* SIG_UNBLOCK */, uintptr(unsafe.Pointer(&set)), uintptr(unsafe.Pointer(&old)), 8, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

// verifyGoChildDisposition fails closed unless SIGCHLD has a handler-based
// disposition without SA_NOCLDWAIT: only then does the kernel reserve exited
// children for the sole waiter. SIG_IGN or SA_NOCLDWAIT would auto-reap and
// make every later wait return ECHILD.
func verifyGoChildDisposition() error {
	var old struct {
		handler  uintptr
		flags    uint64
		restorer uint64
		mask     uint64
	}
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGCHLD), 0, uintptr(unsafe.Pointer(&old)), 8, 0, 0)
	runtime.KeepAlive(&old)
	if errno != 0 {
		return errors.New("SIGCHLD disposition cannot be verified")
	}
	if old.handler <= 1 || old.flags&0x2 != 0 { // SIG_DFL/SIG_IGN or SA_NOCLDWAIT
		return errors.New("SIGCHLD cannot reserve an exited child")
	}
	return nil
}
