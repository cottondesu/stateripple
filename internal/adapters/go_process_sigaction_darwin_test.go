//go:build darwin && !ios

package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// F03-RR-02 regression coverage for resetSignalDefault's sigaction ABI.
//
// xnu's raw SYS_SIGACTION copies the NEW action in as the 24-byte kernel
// `struct __sigaction` (handler@0, sa_tramp@8, sa_mask@16, sa_flags@20),
// while the OLD-action copy-out is the 16-byte libc `struct sigaction`
// (handler@0, sa_mask@8, sa_flags@12). The pre-hardening code passed a
// 16-byte zeroed struct, so the kernel read 8 bytes past the variable as
// sa_mask/sa_flags (independently measured mask=0xe67270, flags=0x1), and
// the "reset" could install a random signal mask and flags instead of a
// clean SIG_DFL.
//
// The test has two layers:
//
//   - structural: sigactionKernel is exactly 24 bytes with the kernel field
//     offsets, and resetSignalDefault's zero value is that type, so a clean
//     SIG_DFL/empty-mask/no-flags action is what the kernel receives;
//   - behavioral, in a disposable child: install a sentinel action whose
//     mask/flags live ONLY at kernel-layout offsets 16/20 (0x10, 0x2) and
//     read the disposition back. Those values can round-trip only if the
//     kernel parsed the input at the 24-byte kernel offsets — a 16-byte
//     copy-in would have read the zeroed tramp slot instead and returned
//     mask=0/flags=0. After resetSignalDefault, the same readback must show
//     handler=SIG_DFL, mask=0, flags=0. The post-reset zero check is
//     probabilistic evidence against a reverted 16-byte zeroed variable
//     (the garbage it exposes is only usually nonzero); the sentinel
//     round-trip above is the deterministic ABI pin.
//
// darwin/arm64 is executed here; darwin/amd64 is cross-compile-checked only
// (no amd64 host measured — recorded as NOT RUN in the hardening evidence).
func TestResetSignalDefaultDarwinAbi(t *testing.T) {
	// Structural layer: the type is the 24-byte kernel ABI.
	if got := unsafe.Sizeof(sigactionKernel{}); got != 24 {
		t.Fatalf("sizeof(sigactionKernel) = %d, want 24 (xnu struct __sigaction)", got)
	}
	if got := unsafe.Offsetof(sigactionKernel{}.handler); got != 0 {
		t.Fatalf("handler offset = %d, want 0", got)
	}
	if got := unsafe.Offsetof(sigactionKernel{}.tramp); got != 8 {
		t.Fatalf("sa_tramp offset = %d, want 8", got)
	}
	if got := unsafe.Offsetof(sigactionKernel{}.mask); got != 16 {
		t.Fatalf("sa_mask offset = %d, want 16", got)
	}
	if got := unsafe.Offsetof(sigactionKernel{}.flags); got != 20 {
		t.Fatalf("sa_flags offset = %d, want 20", got)
	}

	// Behavioral layer: run the probe in a disposable child so the shared
	// test process never changes its own SIGUSR2 disposition.
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestSigactionAbiChild$")
	cmd.Env = append(os.Environ(), "SR_F03_SIGACTION_PROBE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe child: %v\n%s", err, out)
	}

	var before16, after16 abiView16
	var before24, after24 abiView24
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "PROBE ") {
			continue
		}
		var err error
		switch {
		case strings.HasPrefix(line, "PROBE before16 "):
			before16, err = parse16(line[len("PROBE before16 "):])
		case strings.HasPrefix(line, "PROBE after16 "):
			after16, err = parse16(line[len("PROBE after16 "):])
		case strings.HasPrefix(line, "PROBE before24 "):
			before24, err = parse24(line[len("PROBE before24 "):])
		case strings.HasPrefix(line, "PROBE after24 "):
			after24, err = parse24(line[len("PROBE after24 "):])
		default:
			err = fmt.Errorf("unknown probe line %q", line)
		}
		if err != nil {
			t.Fatalf("parse %q: %v", line, err)
		}
	}

	// ABI discrimination: the sentinel mask/flags (16, 2) were stored only
	// at kernel offsets 16/20 of the input; the read-back shows them only
	// if the kernel copy-in parsed those offsets. Exactly one of the two
	// read-back layouts must carry them.
	eff16 := before16.mask == 16 && before16.flags == 2 && before16.handler == 1
	eff24 := before24.mask == 16 && before24.flags == 2 && before24.handler == 1
	switch {
	case eff16 && eff24:
		t.Fatalf("both read-back layouts carry the sentinel; probe is inconclusive: %+v / %+v", before16, before24)
	case !eff16 && !eff24:
		t.Fatalf("neither read-back layout carries the sentinel {mask=16, flags=2, handler=1}: got16=%+v got24=%+v — kernel copy-in did not parse the 24-byte kernel layout", before16, before24)
	case eff16:
		// Old-action copy-out is the 16-byte libc layout; the 24-byte view
		// must still hold its sentinel tail (copy-out wrote ≤16 bytes).
		if before24.mask == 16 || before24.flags == 2 {
			t.Fatalf("24-byte view unexpectedly carries sentinel values: %+v", before24)
		}
		if after16.handler != 0 || after16.mask != 0 || after16.flags != 0 {
			t.Fatalf("after resetSignalDefault: 16-byte view = %+v, want handler=0 mask=0 flags=0 (clean SIG_DFL)", after16)
		}
	default:
		if after24.handler != 0 || after24.mask != 0 || after24.flags != 0 {
			t.Fatalf("after resetSignalDefault: 24-byte view = %+v, want handler=0 mask=0 flags=0 (clean SIG_DFL)", after24)
		}
	}
}

// abiView16 is the read-back through the 16-byte libc layout
// (handler@0, sa_mask@8, sa_flags@12) — the layout of the old-action
// copy-out that verifyGoChildDisposition also relies on.
type abiView16 struct {
	handler uintptr
	mask    uint32
	flags   int32
}

// abiView24 is the read-back through the 24-byte kernel layout
// (handler@0, sa_tramp@8, sa_mask@16, sa_flags@20).
type abiView24 struct {
	handler uintptr
	tramp   uintptr
	mask    uint32
	flags   int32
}

func parse16(s string) (abiView16, error) {
	var v abiView16
	var mask, flags int64
	n, err := fmt.Sscanf(s, "h=%d m=%d f=%d", &v.handler, &mask, &flags)
	if err != nil || n != 3 {
		return v, fmt.Errorf("malformed 16-byte view %q", s)
	}
	v.mask, v.flags = uint32(mask), int32(flags)
	return v, nil
}

func parse24(s string) (abiView24, error) {
	var v abiView24
	var mask, flags int64
	n, err := fmt.Sscanf(s, "h=%d t=%d m=%d f=%d", &v.handler, &v.tramp, &mask, &flags)
	if err != nil || n != 4 {
		return v, fmt.Errorf("malformed 24-byte view %q", s)
	}
	v.mask, v.flags = uint32(mask), int32(flags)
	return v, nil
}

// TestSigactionAbiChild is the disposable probe child for
// TestResetSignalDefaultDarwinAbi. It returns silently unless activated via
// SR_F03_SIGACTION_PROBE=1, so ordinary test runs execute nothing here.
func TestSigactionAbiChild(t *testing.T) {
	if os.Getenv("SR_F03_SIGACTION_PROBE") != "1" {
		return
	}
	const sentinelFill = 0x5A5A5A5A

	// (a) Install a sentinel action whose discriminating values live ONLY
	// at kernel offsets: handler=SIG_IGN, tramp=0, mask=0x10, flags=0x2
	// (SA_RESTART). A 16-byte copy-in would read mask=flags=0 from the
	// zeroed tramp slot instead.
	install := sigactionKernel{handler: 1, tramp: 0, mask: 0x10, flags: 0x2}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGUSR2), uintptr(unsafe.Pointer(&install)), 0, 0, 0, 0); errno != 0 {
		fmt.Printf("PROBE error install errno=%d\n", int(errno))
		os.Exit(3)
	}

	// (b) Read the disposition back through BOTH layouts, pre-filled with
	// sentinels so untouched bytes are identifiable.
	v16 := abiView16{handler: uintptr(sentinelFill)<<32 | uintptr(sentinelFill), mask: sentinelFill, flags: int32(sentinelFill)}
	v24 := abiView24{handler: uintptr(sentinelFill)<<32 | uintptr(sentinelFill), tramp: uintptr(sentinelFill)<<32 | uintptr(sentinelFill), mask: sentinelFill, flags: int32(sentinelFill)}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGUSR2), 0, uintptr(unsafe.Pointer(&v16)), 0, 0, 0); errno != 0 {
		fmt.Printf("PROBE error query16 errno=%d\n", int(errno))
		os.Exit(3)
	}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGUSR2), 0, uintptr(unsafe.Pointer(&v24)), 0, 0, 0); errno != 0 {
		fmt.Printf("PROBE error query24 errno=%d\n", int(errno))
		os.Exit(3)
	}
	fmt.Printf("PROBE before16 h=%d m=%d f=%d\n", v16.handler, v16.mask, v16.flags)
	fmt.Printf("PROBE before24 h=%d t=%d m=%d f=%d\n", v24.handler, v24.tramp, v24.mask, v24.flags)

	// (c) The production reset under test.
	if err := resetSignalDefault(syscall.SIGUSR2); err != nil {
		fmt.Printf("PROBE error reset %v\n", err)
		os.Exit(3)
	}

	// (d) Read back again through both layouts.
	r16 := abiView16{handler: uintptr(sentinelFill)<<32 | uintptr(sentinelFill), mask: sentinelFill, flags: int32(sentinelFill)}
	r24 := abiView24{handler: uintptr(sentinelFill)<<32 | uintptr(sentinelFill), tramp: uintptr(sentinelFill)<<32 | uintptr(sentinelFill), mask: sentinelFill, flags: int32(sentinelFill)}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGUSR2), 0, uintptr(unsafe.Pointer(&r16)), 0, 0, 0); errno != 0 {
		fmt.Printf("PROBE error requery16 errno=%d\n", int(errno))
		os.Exit(3)
	}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_SIGACTION, uintptr(syscall.SIGUSR2), 0, uintptr(unsafe.Pointer(&r24)), 0, 0, 0); errno != 0 {
		fmt.Printf("PROBE error requery24 errno=%d\n", int(errno))
		os.Exit(3)
	}
	fmt.Printf("PROBE after16 h=%d m=%d f=%d\n", r16.handler, r16.mask, r16.flags)
	fmt.Printf("PROBE after24 h=%d t=%d m=%d f=%d\n", r24.handler, r24.tramp, r24.mask, r24.flags)
	os.Exit(0)
}

// TestSupervisorMirrorClassificationOnDarwin is the darwin-side check of the
// H-02 hardening, scoped to exactly what darwin can assert (F03-HR-03: the
// previous TestSupervisorMirrorCoreIsSuppressedOnDarwin asserted the WORKER's
// directory while never raising RLIMIT_CORE, so it could not fail on a core
// and its docstring overclaimed):
//
//   - the mirror self-kill classification stays an ordinary *exec.ExitError
//     carrying the worker's signal (the H-02 fix must not change it), and
//   - the SUPERVISOR's working directory — a disposable helper child's cwd,
//     which is what the supervisor actually inherits — gains no file from
//     the supervised run (the parent-side No-Clobber invariant).
//
// It deliberately does NOT claim core-file suppression on darwin: core files
// go to the host-global /cores (kern.corefile) and the default soft
// RLIMIT_CORE is 0, so a cwd-core assertion here would be vacuous, and
// probing a real /cores dump would write host-global files on a shared dev
// machine — recorded as NOT RUN in the evidence. macOS ReportCrash .ips
// reports are not asserted either: RLIMIT_CORE does not govern them
// (F03-HR-04). The RLIMIT_CORE=0 mechanism itself (timing and scope) is
// pinned by TestSupervisorMirrorCoreLimitStatic, and the worker's dump
// budget by TestGoProcessWorkerCoreLimitNotInherited.
func TestSupervisorMirrorClassificationOnDarwin(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGSEGV, syscall.SIGABRT} {
		t.Run(signalName(sig), func(t *testing.T) {
			// The supervisor inherits the helper's cwd, so this is the
			// directory a supervisor-side core would clobber on a
			// core-to-cwd system (the Linux test covers that case for
			// real; here the assertion is the no-file invariant itself).
			supDir := t.TempDir()
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			helper := exec.Command(bin, "-test.run=^TestSupervisorMirrorClassificationChild$")
			helper.Env = append(os.Environ(),
				"SR_F03_DARWIN_CORE_CHILD=1",
				"STATERIPPLE_PROCESS_SIGNAL="+fmt.Sprint(int(sig)))
			helper.Dir = supDir
			out, err := helper.CombinedOutput()
			if err != nil {
				t.Fatalf("helper child: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), "PROBE classification-ok") {
				t.Fatalf("helper did not confirm the mirror classification:\n%s", out)
			}
			entries, rerr := os.ReadDir(supDir)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if len(entries) != 0 {
				names := make([]string, len(entries))
				for i, e := range entries {
					names[i] = e.Name()
				}
				t.Fatalf("supervisor working directory gained files: %v", names)
			}
		})
	}
}

// TestSupervisorMirrorClassificationChild is the disposable helper for
// TestSupervisorMirrorClassificationOnDarwin. It returns silently unless
// activated via SR_F03_DARWIN_CORE_CHILD=1. It runs the real supervised
// pipeline with a worker dying natively by STATERIPPLE_PROCESS_SIGNAL and
// asserts the exit-status mirror; the parent asserts the cwd invariant.
func TestSupervisorMirrorClassificationChild(t *testing.T) {
	if os.Getenv("SR_F03_DARWIN_CORE_CHILD") != "1" {
		return
	}
	sigNum := 0
	if _, err := fmt.Sscan(os.Getenv("STATERIPPLE_PROCESS_SIGNAL"), &sigNum); err != nil {
		fmt.Printf("PROBE error signal-env %v\n", err)
		os.Exit(3)
	}
	sig := syscall.Signal(sigNum)
	ready := filepath.Join(t.TempDir(), "r")
	ctx := context.Background()
	cmd := signalFixture(t, ctx, sig, ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := runGoProcess(ctx, cmd)
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		fmt.Printf("PROBE error classification %v (%T)\n", err, err)
		os.Exit(3)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != sig {
		fmt.Printf("PROBE error mirror-status %v\n", err)
		os.Exit(3)
	}
	fmt.Printf("PROBE classification-ok %v\n", sig)
}
