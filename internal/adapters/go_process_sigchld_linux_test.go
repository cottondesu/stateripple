//go:build linux && !android

package adapters

import (
	"syscall"
	"unsafe"
)

// setSIGCHLDIgnoreForTest installs SIG_IGN for SIGCHLD in the CURRENT
// process. It is only safe inside the dedicated disposable fixture child:
// the experiment must never run in the shared test process, because every
// concurrent or later child wait would silently auto-reap (ECHILD).
func setSIGCHLDIgnoreForTest() (restore func(), ok bool) {
	type sigact struct {
		handler  uintptr
		flags    uint64
		restorer uintptr
		mask     uint64
	}
	act := sigact{handler: 1} // SIG_IGN
	var old sigact
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGCHLD), uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&old)), 8, 0, 0)
	if errno != 0 {
		return func() {}, false
	}
	return func() {
		// sigsetsize must be 8 for arm64 linux or the call fails EINVAL.
		syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGCHLD), uintptr(unsafe.Pointer(&old)), 0, 8, 0, 0)
	}, true
}
