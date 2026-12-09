//go:build darwin && !ios

package adapters

import (
	"syscall"
	"unsafe"
)

// setSIGCHLDIgnoreForTest installs SIG_IGN for SIGCHLD in the CURRENT
// process. It is only safe inside the dedicated disposable fixture child:
// the raw syscall does not round-trip the runtime disposition exactly on
// darwin, so the caller must be a process that exits immediately after the
// experiment (never the shared test process).
func setSIGCHLDIgnoreForTest() (restore func(), ok bool) {
	type sigact struct {
		handler uintptr
		mask    uint32
		flags   int32
	}
	act := sigact{handler: 1} // SIG_IGN
	var old sigact
	_, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGCHLD), uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&old)), 0, 0, 0)
	if errno != 0 {
		return func() {}, false
	}
	return func() {
		syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGCHLD), uintptr(unsafe.Pointer(&old)), 0, 0, 0, 0)
	}, true
}
