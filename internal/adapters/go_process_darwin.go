//go:build darwin && !ios

package adapters

import (
	"errors"
	"runtime"
	"syscall"
	"unsafe"
)

// pollGoExit performs a non-reaping, non-blocking terminal-state observation
// of the direct child pid (waitid WNOWAIT|WNOHANG). It returns whether a
// terminal exit event (CLD_EXITED, CLD_KILLED, CLD_DUMPED) is available.
// It never collects the child and never waits.
func pollGoExit(pid int) (terminal bool, err error) {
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
		code := *(*int32)(unsafe.Add(unsafe.Pointer(&info), 8))
		siPid := *(*int32)(unsafe.Add(unsafe.Pointer(&info), 12)) // darwin siginfo_t: si_pid follows the three int32 header
		if siPid == 0 {
			return false, nil // no terminal state pending
		}
		switch code {
		case 1, 2, 3: // CLD_EXITED, CLD_KILLED, CLD_DUMPED
			return true, nil
		default:
			// Stopped/trapped/continued events are not terminal exits
			// (Go issue 19314 quirks included); keep polling.
			return false, nil
		}
	}
	return false, syscall.EINTR
}

// sigactionKernel is xnu's 24-byte `struct __sigaction`, the ABI the raw
// SYS_SIGACTION reads for the NEW action: handler@0, sa_tramp@8,
// sa_mask@16 (uint32), sa_flags@20 (int32). It is NOT the 16-byte libc
// `struct sigaction` (no sa_tramp) that the old-action copy-out uses.
// F03-RR-02: the previous 16-byte struct let the kernel read 8 bytes past
// the variable as sa_mask/sa_flags. The size and field offsets are pinned
// by TestResetSignalDefaultDarwinAbi, which also reads the installed
// disposition back and asserts mask==0 && flags==0 after the reset.
type sigactionKernel struct {
	handler uintptr
	tramp   uintptr
	mask    uint32
	flags   int32
}

// resetSignalDefault restores sig's disposition to SIG_DFL with an empty
// mask and unblocks it, so a self-directed kill is delivered natively instead
// of being intercepted by a Go runtime handler (F03-IR-06). It is used only
// on the supervisor's mirror-exit path, immediately before self-termination;
// an error is reported but the caller proceeds with the kill regardless —
// the mirror is best effort and the parent classifies from the COMPLETE
// frame. darwin's sigaction takes the action struct by pointer and
// sigprocmask takes the mask by value (sigset_t is a uint32 bitmap).
func resetSignalDefault(sig syscall.Signal) error {
	var act sigactionKernel // fully zeroed: SIG_DFL, no tramp, empty mask, no flags
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&act)), 0, 0, 0, 0); errno != 0 {
		return errno
	}
	var old uint32
	// darwin's syscall package exports neither the how codes nor a
	// Sigprocmask wrapper, and the raw sigprocmask syscall takes the mask
	// AND the old-mask slots as pointers (passing the mask by value returns
	// EFAULT on arm64). SIG_UNBLOCK=2 in the BSD ABI (xnu bsd/sys/signal.h).
	mask := uint32(1) << (sig - 1)
	if _, _, errno := syscall.RawSyscall(syscall.SYS_SIGPROCMASK, 2 /*SIG_UNBLOCK*/, uintptr(unsafe.Pointer(&mask)), uintptr(unsafe.Pointer(&old))); errno != 0 {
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
		handler uintptr
		mask    uint32
		flags   int32
	}
	_, _, errno := syscall.RawSyscall(syscall.SYS_SIGACTION, uintptr(syscall.SIGCHLD), 0, uintptr(unsafe.Pointer(&old)))
	runtime.KeepAlive(&old)
	if errno != 0 {
		return errors.New("SIGCHLD disposition cannot be verified")
	}
	if old.handler <= 1 || old.flags&0x0020 != 0 { // SIG_DFL/SIG_IGN or SA_NOCLDWAIT
		return errors.New("SIGCHLD cannot reserve an exited child")
	}
	return nil
}
