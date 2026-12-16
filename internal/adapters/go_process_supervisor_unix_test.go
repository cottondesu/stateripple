//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Raw protocol tests speak the private supervisor wire protocol directly
// against a real supervisor process spawned from this test binary. They pin
// the IPC boundary of the adopted implementation plan: unknown frames,
// reordering, oversize lines, pre-start cancellation, worker-start failures,
// and EOF-during-worker behavior are all permanent protocol violations or
// defined aborts.

type rawSup struct {
	t       *testing.T
	cmd     *exec.Cmd
	ctrlW   *os.File
	statR   *os.File
	outR    *os.File
	werrR   *os.File
	statBuf []byte
	seq     int
	waited  bool
}

func fixtureWorkerConfig(t *testing.T, mode, ready string) *goSupConfig {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &goSupConfig{
		Path: bin,
		Argv: []string{bin, "-test.run=^TestGoProcessFixture$"},
		Env:  append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE="+mode, "STATERIPPLE_PROCESS_READY="+ready),
	}
}

func startRawSupervisor(t *testing.T, cfg *goSupConfig) *rawSup {
	t.Helper()
	return startRawSupervisorEnv(t, cfg, nil)
}

// startRawSupervisorEnv spawns a raw supervisor with extra environment
// entries appended to the production role environment (used by fault
// injection to force observation branches; F03-IR-03/RR-8).
func startRawSupervisorEnv(t *testing.T, cfg *goSupConfig, extraEnv []string) *rawSup {
	t.Helper()
	return startRawSupervisorOpt(t, cfg, extraEnv, nil, nil)
}

// startRawSupervisorOpt is the general raw spawn: rawConfig, when non-nil,
// replaces the encoded worker config (to reach pre-READY failures), and
// stderr, when non-nil, captures the supervisor's own stderr.
func startRawSupervisorOpt(t *testing.T, cfg *goSupConfig, extraEnv []string, rawConfig []byte, stderr io.Writer) *rawSup {
	t.Helper()
	ctrlR, ctrlW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	statR, statW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	configR, configW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	werrR, werrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if rawSupervisorBinary != "" {
		bin = rawSupervisorBinary
	}
	nonce, err := newSupervisorNonce()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Stdin = ctrlR
	cmd.Stdout = statW
	cmd.Stderr = stderr
	cmd.Env = supervisorRoleEnv(nonce)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.ExtraFiles = []*os.File{configR, outW, werrW}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctrlR.Close()
	statW.Close()
	configR.Close()
	outW.Close()
	werrW.Close()

	data := rawConfig
	if data == nil {
		data, err = encodeSupConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writeRawSupConfig(configW, data); err != nil {
		t.Fatal(err)
	}
	configW.Close()

	rs := &rawSup{t: t, cmd: cmd, ctrlW: ctrlW, statR: statR, outR: outR, werrR: werrR}
	t.Cleanup(func() {
		if rs.waited {
			rs.statR.Close()
			rs.outR.Close()
			rs.werrR.Close()
			return
		}
		rs.ctrlW.Close()
		// Sequential, like the product's own teardown: see endSequentially.
		// It sets the waited flag first, so a re-entered cleanup never
		// repeats the signal or the wait; it only reaches the pipe closes.
		if _, _, endErr := rs.endSequentially(5 * time.Second); endErr != nil {
			t.Errorf("raw supervisor cleanup: %v", endErr)
		}
		rs.statR.Close()
		rs.outR.Close()
		rs.werrR.Close()
	})
	return rs
}

func writeRawSupConfig(f *os.File, data []byte) error {
	if err := f.SetWriteDeadline(time.Now().Add(goSupConfigDeadline)); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil && !errors.Is(err, syscall.EINTR) {
		return err
	}
	return nil
}

func (rs *rawSup) readStat(timeout time.Duration) (statFrame, bool) {
	rs.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if i := indexByte(rs.statBuf, '\n'); i >= 0 {
			line := rs.statBuf[:i]
			rs.statBuf = rs.statBuf[i+1:]
			var f statFrame
			if err := decodeSupFrame(line, &f); err != nil {
				return f, false
			}
			return f, true
		}
		_ = rs.statR.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		var tmp [512]byte
		n, err := rs.statR.Read(tmp[:])
		if n > 0 {
			rs.statBuf = append(rs.statBuf, tmp[:n]...)
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return statFrame{}, false
		}
	}
	return statFrame{}, false
}

func (rs *rawSup) expectStat(t *testing.T, typ string, timeout time.Duration) statFrame {
	t.Helper()
	f, ok := rs.readStat(timeout)
	if !ok {
		t.Fatalf("no stat frame within %s (want %s)", timeout, typ)
	}
	if f.T != typ {
		t.Fatalf("stat frame %s, want %s (%+v)", f.T, typ, f)
	}
	return f
}

// expectStatSeq is expectStat with the status sequence asserted.
func (rs *rawSup) expectStatSeq(t *testing.T, typ string, seq int, timeout time.Duration) statFrame {
	t.Helper()
	f := rs.expectStat(t, typ, timeout)
	if f.S != seq {
		t.Fatalf("stat frame %s sequence = %d, want %d (%+v)", f.T, f.S, seq, f)
	}
	return f
}

// expectFatal expects a FATAL frame at the given sequence with the given
// cause and errno.
func (rs *rawSup) expectFatal(t *testing.T, seq int, cause string, errno int) statFrame {
	t.Helper()
	f := rs.expectStatSeq(t, statFatal, seq, 5*time.Second)
	if f.Cause != cause || f.Errno != errno {
		t.Fatalf("fatal frame = %+v, want cause %s errno %d", f, cause, errno)
	}
	return f
}

// writeRawCtrl writes a pre-encoded control line without touching rs.seq.
func (rs *rawSup) writeRawCtrl(t *testing.T, line []byte) {
	t.Helper()
	if err := rs.ctrlW.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.ctrlW.Write(line); err != nil {
		t.Fatal(err)
	}
}

func (rs *rawSup) sendCtrl(t *testing.T, typ string, stop bool) {
	t.Helper()
	rs.seq++
	f := ctrlFrame{T: typ, S: rs.seq, Stop: stop}
	if err := writeSupFrame(rs.ctrlW, &f, time.Second); err != nil {
		t.Fatalf("ctrl %s: %v", typ, err)
	}
}

func (rs *rawSup) waitExit(t *testing.T) error {
	t.Helper()
	rs.waited = true
	return rs.cmd.Wait()
}

func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	t.Fatalf("supervisor wait error: %v", err)
	return -1
}

func TestSupervisorRawHappyPath(t *testing.T) {
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "success", filepath.Join(t.TempDir(), "r")))
	// READY 1, STARTED 2, EXIT_OBSERVED 3, COMPLETE 4: one status sequence.
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	started := rs.expectStatSeq(t, statStarted, 2, 5*time.Second)
	if started.Pid <= 1 {
		t.Fatalf("started pid = %d", started.Pid)
	}
	rs.expectStatSeq(t, statExitObserved, 3, 5*time.Second)
	rs.sendCtrl(t, ctrlFinalize, false)
	complete := rs.expectStatSeq(t, statComplete, 4, 5*time.Second)
	if !complete.Reaped || !complete.Exited || complete.Code != 0 || complete.Echild {
		t.Fatalf("complete = %+v", complete)
	}
	if code := exitCodeOf(t, rs.waitExit(t)); code != 0 {
		t.Fatalf("supervisor exit = %d, want 0 (worker mirror)", code)
	}
	out, _ := io.ReadAll(rs.outR)
	if string(out) != "stdout bytes" {
		t.Fatalf("worker stdout = %q", out)
	}
}

func TestSupervisorRawOrdinaryFailureMirror(t *testing.T) {
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "failure", filepath.Join(t.TempDir(), "r")))
	rs.expectStat(t, statReady, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	rs.expectStat(t, statStarted, 5*time.Second)
	rs.expectStat(t, statExitObserved, 5*time.Second)
	rs.sendCtrl(t, ctrlFinalize, false)
	complete := rs.expectStat(t, statComplete, 5*time.Second)
	if !complete.Reaped || !complete.Exited || complete.Code != 7 {
		t.Fatalf("complete = %+v", complete)
	}
	if code := exitCodeOf(t, rs.waitExit(t)); code != 7 {
		t.Fatalf("supervisor exit = %d, want 7 (worker mirror)", code)
	}
}

func TestSupervisorRawPreStartCancelAbortsCleanly(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "block", ready))
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlCancel, false)
	// No started frame may follow: the supervisor exits owning nothing.
	if f, ok := rs.readStat(300 * time.Millisecond); ok {
		t.Fatalf("unexpected frame after pre-start cancel: %+v", f)
	}
	if code := exitCodeOf(t, rs.waitExit(t)); code != 0 {
		t.Fatalf("pre-start cancel exit = %d, want 0", code)
	}
	assertNoWorkerStart(t, ready)
}

func TestSupervisorRawStartFailed(t *testing.T) {
	bad := &goSupConfig{Path: filepath.Join(t.TempDir(), "missing"), Argv: []string{"missing"}, Env: []string{}}
	rs := startRawSupervisor(t, bad)
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	f := rs.expectStatSeq(t, statStartFailed, 2, 5*time.Second)
	if f.Errno == 0 {
		t.Fatalf("start_failed without errno: %+v", f)
	}
	if errno := syscall.Errno(f.Errno); errno != syscall.ENOENT {
		t.Fatalf("start_failed errno = %v, want ENOENT", errno)
	}
	if code := exitCodeOf(t, rs.waitExit(t)); code != 126 {
		t.Fatalf("start-failed exit = %d, want 126", code)
	}
}

func TestSupervisorRawProtocolViolations(t *testing.T) {
	cases := []struct {
		name string
		// line is the control line written after READY.
		line func(t *testing.T) []byte
	}{
		{name: "unknown-frame-type", line: rawCtrl(ctrlFrame{T: "bogus", S: 1})},
		{name: "malformed-json", line: func(*testing.T) []byte { return []byte("{not json\n") }},
		{name: "wrong-state-finalize", line: rawCtrl(ctrlFrame{T: ctrlFinalize, S: 1})},
		// A START whose first frame carries sequence 2 is a gap, not a
		// duplicate: the control sequence starts at 1.
		{name: "start-first-frame-gap", line: rawCtrl(ctrlFrame{T: ctrlStart, S: 2})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ready := filepath.Join(t.TempDir(), "r")
			var stderr bytes.Buffer
			rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "block", ready), nil, nil, &stderr)
			rs.expectStatSeq(t, statReady, 1, 5*time.Second)
			rs.writeRawCtrl(t, tc.line(t))
			// READY is sequence 1: the first post-READY FATAL is sequence 2
			// on the same status pipe, and no worker is ever started.
			rs.expectFatal(t, 2, goCauseProtocol, 0)
			if code := exitCodeOf(t, rs.waitExit(t)); code != 126 {
				t.Fatalf("%s exit = %d, want 126", tc.name, code)
			}
			assertNoWorkerStart(t, ready)
			// A FATAL is reported on the status pipe only.
			if stderr.Len() != 0 {
				t.Fatalf("supervisor stderr = %q, want empty", stderr.String())
			}
		})
	}
}

func TestSupervisorRawOversizeFrameRejected(t *testing.T) {
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "success", filepath.Join(t.TempDir(), "r")))
	rs.expectStat(t, statReady, 5*time.Second)
	// A line longer than the frame cap without a newline must be a
	// permanent protocol violation, not a buffer to grow into.
	if _, err := rs.ctrlW.Write([]byte(strings.Repeat("x", goSupFrameMax+64))); err != nil {
		t.Fatal(err)
	}
	rs.expectStat(t, statFatal, 5*time.Second)
	if code := exitCodeOf(t, rs.waitExit(t)); code != 126 {
		t.Fatalf("oversize exit = %d, want 126", code)
	}
}

func TestSupervisorRawEOFDuringLiveWorkerStopsAndReaps(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "block", ready))
	rs.expectStat(t, statReady, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	started := rs.expectStat(t, statStarted, 5*time.Second)
	worker := started.Pid

	// Parent death: close the control pipe while the worker is alive.
	rs.ctrlW.Close()
	err := rs.waitExit(t)
	if code := exitCodeOf(t, err); code != 125 {
		t.Fatalf("eof exit = %d, want 125", code)
	}
	// The responsive supervisor stopped and collected its own worker before
	// exiting; no COMPLETE frame is sent (the parent is gone).
	if f, ok := rs.readStat(200 * time.Millisecond); ok {
		t.Fatalf("unexpected frame after ctrl EOF: %+v", f)
	}
	awaitProcessStopped(t, worker)
}

func TestSupervisorRawDoubleCancelIdempotent(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "block", ready))
	rs.expectStat(t, statReady, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	started := rs.expectStat(t, statStarted, 5*time.Second)
	worker := started.Pid
	rs.sendCtrl(t, ctrlCancel, false)
	rs.sendCtrl(t, ctrlCancel, false)
	rs.sendCtrl(t, ctrlFinalize, true)
	// CANCEL's group stop may kill the worker before the supervisor reads
	// FINALIZE; the poll tick then legitimately reports exit_observed
	// first (the parent's run loop accepts exactly this ordering, and the
	// exact interleaving is scheduler/timing dependent). Tolerate zero or
	// one exit_observed; anything else before COMPLETE is a protocol
	// violation.
	var complete statFrame
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, ok := rs.readStat(time.Until(deadline))
		if !ok {
			t.Fatalf("no complete within deadline")
		}
		if f.T == statExitObserved {
			continue
		}
		if f.T != statComplete {
			t.Fatalf("stat frame %s before complete", f.T)
		}
		complete = f
		break
	}
	if !complete.Reaped || !complete.Signaled || complete.Signal != int(syscall.SIGKILL) {
		t.Fatalf("complete = %+v", complete)
	}
	err := rs.waitExit(t)
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("supervisor wait = %v, want signal exit", err)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("supervisor exit status = %v", err)
	}
	awaitProcessStopped(t, worker)
}

func TestSupervisorRoleRequiresValidNonce(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A role marker without a valid nonce must fail closed. The child is
	// started with -test.run=^$ so that, even if the dispatch regressed and
	// fell through to the test suite, it could never recurse into the full
	// suite (the subprocess would otherwise hang the parent test).
	for _, env := range [][]string{
		{goSupervisorRoleEnv + "=" + goSupervisorRoleName, goSupervisorNonceEnv + "=garbage"},
		{goSupervisorRoleEnv + "=" + goSupervisorRoleName},
	} {
		cmd := exec.Command(bin, "-test.run=^$")
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 125 {
			t.Fatalf("invalid role env %v: err = %v out = %q", env, err, out)
		}
	}
	// A nonce without the role marker never activates the role: the process
	// runs normally (verified in-process; no subprocess needed).
	for _, kv := range []string{
		goSupervisorNonceEnv + "=" + strings.Repeat("ab", 32),
		goSupervisorRoleEnv + "=somethingelse",
	} {
		parts := strings.SplitN(kv, "=", 2)
		t.Setenv(parts[0], parts[1])
		if HasSupervisorRole() {
			t.Fatalf("role activated by %v", kv)
		}
	}
}

// TestVerifyGoChildDispositionFailClosedOnIgnoredSIGCHLD runs the SIGCHLD
// experiment inside a dedicated disposable child process: altering the
// SIGCHLD disposition of the shared test process would silently auto-reap
// every subsequent child (all waits return ECHILD). The child reports the
// outcome via its exit code.
func TestVerifyGoChildDispositionFailClosedOnIgnoredSIGCHLD(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestSIGCHLDDispositionFixture$", "-test.v")
	cmd.Env = append(os.Environ(), "STATERIPPLE_SIGCHLD_FIXTURE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("disposition fixture failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "SIGCHLD_FIXTURE_OK") {
		t.Fatalf("fixture did not complete: %s", out)
	}
}

// TestSIGCHLDDispositionFixture is the in-child body of the SIGCHLD
// experiment. It never runs as part of the normal suite (guarded by the
// fixture env), and the process exits immediately after the experiment.
func TestSIGCHLDDispositionFixture(t *testing.T) {
	if os.Getenv("STATERIPPLE_SIGCHLD_FIXTURE") != "1" {
		t.Skip("disposable fixture child only")
	}
	restore, ok := setSIGCHLDIgnoreForTest()
	if !ok {
		t.Fatal("cannot install SIG_IGN")
	}
	if err := verifyGoChildDisposition(); err == nil {
		t.Fatal("SIG_IGN disposition not rejected")
	}
	restore()
	if err := verifyGoChildDisposition(); err != nil {
		t.Fatalf("disposition check broken after restore: %v", err)
	}
	t.Log("SIGCHLD_FIXTURE_OK")
}

// setSIGCHLDIgnoreForTest is defined per platform (see
// go_process_sigchld_darwin_test.go / go_process_sigchld_linux_test.go).

// Integration: the supervisor mirrors a signal-killed worker as an ordinary
// *exec.ExitError carrying the signal identity, never a fatal execution
// error (two-lifecycle exit representation).
func TestGoProcessSignalSelfMirror(t *testing.T) {
	ctx := context.Background()
	cmd := processFixture(t, ctx, "signal-self", filepath.Join(t.TempDir(), "r"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := runGoProcess(ctx, cmd)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("signal-self took %v", elapsed)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exec.ExitError", err)
	}
	var geo *goExecutionError
	if errors.As(err, &geo) {
		t.Fatalf("signal-killed worker classified fatal: %v", err)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("exit status = %v, want SIGKILL", err)
	}
}

// Integration: a hung (SIGSTOPed) supervisor is a bounded fatal finalization
// for the parent: idle timeout -> IPC loss -> abort -> guarded kill of the
// parent's own unreaped direct child. The orphaned worker is a documented
// G5 residue that self-exits.
func TestGoProcessStoppedSupervisorIsBoundedFatal(t *testing.T) {
	origIdle, origGuard := goSupIdleDeadline, goSupWaitGuard
	goSupIdleDeadline, goSupWaitGuard = 800*time.Millisecond, 1500*time.Millisecond
	origHook := testHookSupStarted
	supPids := make(chan int, 1)
	testHookSupStarted = func(pid int) {
		select {
		case supPids <- pid:
		default:
		}
	}
	t.Cleanup(func() {
		goSupIdleDeadline, goSupWaitGuard = origIdle, origGuard
		testHookSupStarted = origHook
	})

	ready := filepath.Join(t.TempDir(), "r")
	ctx := context.Background()
	cmd := processFixture(t, ctx, "block", ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- runGoProcess(ctx, cmd) }()

	supPid := <-supPids
	// The pidfile proves the worker started, so the supervisor handshake is
	// complete; freezing it now exercises the mid-worker hang.
	workerPid, _ := readyProcess(t, ready)
	if err := syscall.Kill(supPid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	err := <-done
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("stopped supervisor not bounded: %v", elapsed)
	}
	var geo *goExecutionError
	if !errors.As(err, &geo) || !errors.Is(err, errSupIPC) {
		t.Fatalf("err = %v, want fatal goExecutionError wrapping errSupIPC", err)
	}
	if processRunning(supPid) {
		t.Fatalf("supervisor %d still alive after guard kill", supPid)
	}
	// The worker is never signaled by the parent (G5): it self-exits.
	awaitProcessStopped(t, workerPid)
}

func countOpenFDsForTest() int {
	n := 0
	for fd := 0; fd < 256; fd++ {
		if _, _, errno := syscall.RawSyscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0); errno == 0 {
			n++
		}
	}
	return n
}

// Every runGoProcess invocation must leave file descriptors and goroutines
// exactly as it found them (R12 residue contract, zero tolerance).
func TestGoSupervisorResidueZeroTolerance(t *testing.T) {
	runOnce := func(cancel bool) error {
		ctx := context.Background()
		if cancel {
			var c context.CancelFunc
			ctx, c = context.WithCancel(ctx)
			time.AfterFunc(20*time.Millisecond, c)
		}
		cmd := processFixture(t, ctx, "success", filepath.Join(t.TempDir(), "r"))
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return runGoProcess(ctx, cmd)
	}
	if err := runOnce(false); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseFD := countOpenFDsForTest()
	baseGR := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		if err := runOnce(false); err != nil {
			t.Fatalf("success run %d: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ {
		err := runOnce(true)
		if err == nil {
			continue // cancel landed after completion
		}
		var geo *goExecutionError
		if !errors.As(err, &geo) {
			t.Fatalf("cancel run %d: %v", i, err)
		}
	}

	ok := false
	for i := 0; i < 150; i++ {
		runtime.GC()
		if countOpenFDsForTest() <= baseFD && runtime.NumGoroutine() <= baseGR {
			ok = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ok {
		t.Fatalf("residue: fds %d (base %d), goroutines %d (base %d)",
			countOpenFDsForTest(), baseFD, runtime.NumGoroutine(), baseGR)
	}
	if n := goSupSpawned.Load(); n < 6 {
		t.Fatalf("spawn counter = %d, want >= 6 (residue test must exercise real spawns)", n)
	}
}

// ---------------------------------------------------------------------------
// FATAL sequence coverage. The status sequence is per status pipe: READY is
// sequence 1, a FATAL before READY is sequence 1 (no session exists yet), and
// every FATAL after READY continues the session sequence (2 after READY, 3
// after STARTED, ...). The parent validates the sequence, so a FATAL that
// restarts it is reported as a sequence violation ahead of the fatal cause.
// ---------------------------------------------------------------------------

// assertNoWorkerStart fails when the block fixture left its pidfile: the
// fixture writes it first thing, so a present file means a worker was
// started.
func assertNoWorkerStart(t *testing.T, ready string) {
	t.Helper()
	if _, err := os.Stat(ready); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a worker was started although START was never accepted: %v", err)
	}
}

// rawCtrl encodes a control frame with exactly the sequence the case wants
// to send.
func rawCtrl(f ctrlFrame) func(*testing.T) []byte {
	return func(t *testing.T) []byte {
		t.Helper()
		line, err := encodeSupFrame(f)
		if err != nil {
			t.Fatal(err)
		}
		return line
	}
}

// TestSupervisorRawPreReadyFatalIsSequenceOne: a failure before READY has no
// session yet, so the FATAL frame is the first frame on the status pipe.
func TestSupervisorRawPreReadyFatalIsSequenceOne(t *testing.T) {
	cfg := fixtureWorkerConfig(t, "block", filepath.Join(t.TempDir(), "r"))
	var stderr bytes.Buffer
	rs := startRawSupervisorOpt(t, cfg, nil, []byte("{not json"), &stderr)
	rs.expectFatal(t, 1, goCauseProtocol, 0)
	if code := exitCodeOf(t, rs.waitExit(t)); code != 126 {
		t.Fatalf("pre-READY fatal exit = %d, want 126 (stderr %q)", code, stderr.String())
	}
	// A FATAL is reported on the status pipe only.
	if stderr.Len() != 0 {
		t.Fatalf("supervisor stderr = %q, want empty", stderr.String())
	}
}

// TestSupervisorRawEOFBeforeStartAbortsCleanly: the parent is gone before
// START. The supervisor owns nothing, so it starts nothing, reports nothing
// and exits cleanly.
func TestSupervisorRawEOFBeforeStartAbortsCleanly(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	rs := startRawSupervisor(t, fixtureWorkerConfig(t, "block", ready))
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.ctrlW.Close()
	if code := exitCodeOf(t, rs.waitExit(t)); code != 0 {
		t.Fatalf("ctrl EOF before START exit = %d, want 0 (clean abort)", code)
	}
	if f, ok := rs.readStat(200 * time.Millisecond); ok {
		t.Fatalf("unexpected frame after ctrl EOF: %+v", f)
	}
	assertNoWorkerStart(t, ready)
}

// TestSupervisorRawInvalidFrameAfterStartedIsFatalThree: once READY (1) and
// STARTED (2) were sent, the serve loop reports a control-frame violation as
// FATAL sequence 3 and exits 125 after stopping and reaping the worker.
func TestSupervisorRawInvalidFrameAfterStartedIsFatalThree(t *testing.T) {
	cases := []struct {
		name string
		line func(t *testing.T) []byte
	}{
		{"malformed-json", func(*testing.T) []byte { return []byte("{not json\n") }},
		{"unknown-frame-type", rawCtrl(ctrlFrame{T: "bogus", S: 2})},
		// Control sequence 1 was consumed by START: repeating it is a
		// duplicate and skipping it is a gap, whatever the frame type.
		{"duplicate-control-sequence", rawCtrl(ctrlFrame{T: ctrlCancel, S: 1})},
		{"control-sequence-gap", rawCtrl(ctrlFrame{T: ctrlCancel, S: 3})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "block", filepath.Join(t.TempDir(), "r")), nil, nil, &stderr)
			rs.expectStatSeq(t, statReady, 1, 5*time.Second)
			rs.sendCtrl(t, ctrlStart, false)
			started := rs.expectStatSeq(t, statStarted, 2, 5*time.Second)
			rs.writeRawCtrl(t, tc.line(t))
			rs.expectFatal(t, 3, goCauseProtocol, 0)
			if code := exitCodeOf(t, rs.waitExit(t)); code != 125 {
				t.Fatalf("%s exit = %d, want 125", tc.name, code)
			}
			awaitProcessStopped(t, started.Pid)
			// A FATAL is reported on the status pipe only: the supervisor
			// writes nothing to stderr once a session exists.
			if stderr.Len() != 0 {
				t.Fatalf("supervisor stderr = %q, want empty", stderr.String())
			}
		})
	}
}

// awaitWorkerExitPending waits, without reaping, until the child's exit is
// pending.
func awaitWorkerExitPending(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if terminal, _ := pollGoExit(pid); terminal {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("worker %d did not exit within the bound", pid)
}

// TestSupervisorFatalExitWaitsOnce pins the session-level contract of a
// post-READY fatal exit in-process, on the same order as the
// group-verification failure path (stop, wait once, fatal exit): READY is
// sequence 1, FATAL is sequence 2 with cause and errno intact, the exit code
// is 126, the owner ledger shows exactly one wait request and one return
// with the worker reaped, and a second wait request is refused.
func TestSupervisorFatalExitWaitsOnce(t *testing.T) {
	statR, statW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer statR.Close()
	defer statW.Close()
	s := &supSession{stat: statW, owner: newGoOwner()}
	if err := s.sendStat(statFrame{T: statReady}); err != nil {
		t.Fatal(err)
	}
	child := processFixture(t, context.Background(), "success", filepath.Join(t.TempDir(), "r"))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	s.owner.startSuccess()
	s.wcmd = child
	s.workerPid = child.Process.Pid
	awaitWorkerExitPending(t, s.workerPid)

	s.groupStop()
	_ = s.soleWaitAndReport()
	if code := s.fatalExit(goCauseInternal, int(syscall.ESRCH)); code != 126 {
		t.Fatalf("fatalExit = %d, want 126", code)
	}
	reader := newGoSupLineReader(statR, time.Second)
	readFrame := func(want string) statFrame {
		t.Helper()
		line, rerr := reader.next()
		if rerr != nil {
			t.Fatalf("read %s: %v", want, rerr)
		}
		var f statFrame
		if err := decodeSupFrame(line, &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if f := readFrame("ready"); f.T != statReady || f.S != 1 {
		t.Fatalf("first frame = %+v, want READY sequence 1", f)
	}
	f := readFrame("fatal")
	if f.T != statFatal || f.S != 2 || f.Cause != goCauseInternal || f.Errno != int(syscall.ESRCH) {
		t.Fatalf("fatal frame = %+v, want fatal sequence 2, cause internal, errno ESRCH", f)
	}
	if st := s.owner.snapshot(); st.WaitReqs != 1 || st.Returns != 1 || !st.Reaped {
		t.Fatalf("owner ledger = %+v, want one wait request, one return, reaped", st)
	}
	again := s.owner.beginWait(goOwnerIdentity{
		DirectChild: true, SoleOwner: true, OSWaitRight: true,
		NotAlreadyReap: true, ReuseSafe: true, CmdConsistent: true,
	})
	if !errors.Is(again, errOwnerDuplicateWaitStart) {
		t.Fatalf("second wait request = %v, want a duplicate-wait refusal", again)
	}
}

// TestSupervisorFatalSeqStatic pins the sequence rule at the source level:
// supervisorFatal (a fresh session, FATAL sequence 1) is called only inside
// runSupervisor before READY is sent. From READY on, a fatal exit must go
// through the session, whose status sequence READY already started.
func TestSupervisorFatalSeqStatic(t *testing.T) {
	src, err := os.ReadFile("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "go_process_supervisor_unix.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	isIdent := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	readyPos := token.NoPos
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runSupervisor" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "sendStat" || len(call.Args) != 1 {
				return true
			}
			lit, ok := call.Args[0].(*ast.CompositeLit)
			if !ok || len(lit.Elts) != 1 {
				return true
			}
			kv, ok := lit.Elts[0].(*ast.KeyValueExpr)
			if !ok || !isIdent(kv.Key, "T") || !isIdent(kv.Value, "statReady") {
				return true
			}
			readyPos = call.Pos()
			return true
		})
	}
	if readyPos == token.NoPos {
		t.Fatal("runSupervisor does not send READY")
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if !isIdent(call.Fun, "supervisorFatal") {
				return true
			}
			if fn.Name.Name != "runSupervisor" || call.Pos() > readyPos {
				t.Errorf("supervisorFatal at %s: a FATAL from READY on must continue the session sequence (fatalExit), not restart it",
					fset.Position(call.Pos()))
			}
			return true
		})
	}
}

// ---------------------------------------------------------------------------
// The kernel premise of the group verification, and the supervisor's
// diagnostic-I/O boundary: a FATAL is reported on the status pipe only.
// ---------------------------------------------------------------------------

// TestSupervisorGroupVerifyKernelSemantics records the kernel premise behind
// the supervisor's post-start group verification (syscall.Getpgid on the
// worker right after its Start). A direct child that already exited but is
// not reaped keeps its process group on Linux; on macOS getpgid(2) on the
// same child fails with ESRCH. A failed verification therefore can mean
// "the worker exited before the check ran" on macOS, and is a fatal
// condition on both systems: the supervisor stops, waits once and exits
// 126 (never a normal path).
func TestSupervisorGroupVerifyKernelSemantics(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(bin, "-test.run=^TestGoProcessFixture$")
	child.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE=success")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait() // the single reap, on every path
	pid := child.Process.Pid
	awaitWorkerExitPending(t, pid)
	pgid, gerr := syscall.Getpgid(pid)
	if runtime.GOOS == "darwin" {
		if !errors.Is(gerr, syscall.ESRCH) {
			t.Fatalf("getpgid on an exited-unreaped child = %d, %v; want ESRCH", pgid, gerr)
		}
		return
	}
	if gerr != nil || pgid != pid {
		t.Fatalf("getpgid on an exited-unreaped child = %d, %v; want %d, <nil>", pgid, gerr, pid)
	}
}

// fatalExitBound bounds the wait for a supervisor exit after its FATAL
// frame. The block fixture lives for four seconds and exits on its own, so
// every bound below stays well inside that lifetime.
const fatalExitBound = 1500 * time.Millisecond

// reapBound bounds the wait for the supervisor's hold after the group
// verification and for the group member's death. The overlaid
// supervisor holds its FATAL far longer, so a skipped wait cannot pass
// by timing out.
const reapBound = 5 * time.Second

// awaitFile waits until path exists.
func awaitFile(path string, budget time.Duration) bool {
	until := time.Now().Add(budget)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if !time.Now().Before(until) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// processEntryExists reports whether the process entry of pid still
// exists, including a zombie that nobody has reaped yet: /proc keeps
// the entry of a zombie on linux, and on darwin kill(pid, 0) still
// finds it.
func processEntryExists(pid int) bool {
	if runtime.GOOS == "linux" {
		_, err := os.Stat("/proc/" + strconv.Itoa(pid))
		return err == nil
	}
	return syscall.Kill(pid, 0) == nil
}

// startBlockWorker completes the handshake with the block fixture.
func startBlockWorker(t *testing.T, rs *rawSup) statFrame {
	t.Helper()
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	return rs.expectStatSeq(t, statStarted, 2, 5*time.Second)
}

// fullStderrPipe returns the write end of a pipe that is already full: a
// child using it as stderr blocks on its first write.
func fullStderrPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	fd := int(w.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	full := false
	buf := make([]byte, 64*1024)
	for i := 0; i < 16 && !full; i++ {
		// Raw syscall on purpose: os.File.Write would park in the Go poller
		// (waitWrite) instead of returning EAGAIN, and hang this test.
		if _, err := syscall.Write(fd, buf); err != nil {
			if !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("prefill the stderr pipe: %v", err)
			}
			full = true
		}
	}
	if !full {
		t.Fatal("the stderr pipe did not fill within the write bound")
	}
	// The child inherits the same open file description: blocking again.
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	return w
}

// endSequentially ends the raw supervisor the way the product ends its own
// supervisor (supSequentialWait): Wait and Kill never run at the same time
// and Wait runs at most once per rawSup. The exit is observed without
// reaping until the deadline. A terminal observation goes to the single
// Wait. ECHILD means the supervisor is no longer a waitable child of this
// test and is never signalled. Any other observation error keeps observing.
// At the deadline the supervisor is killed only while it is provably still
// this test's unreaped direct child (a fresh non-terminal observation, so
// its PID is reserved) and the SIGCHLD disposition reserves exited children
// (verifyGoChildDisposition). When that cannot be confirmed, or the Kill
// fails, nothing further is done: no signal, no Wait on a live child, and
// endErr says so. timedOut reports that the deadline was reached without a
// terminal observation. The durations are observations, not bounds: they
// assume the OS keeps making progress.
func (rs *rawSup) endSequentially(d time.Duration) (waitErr error, timedOut bool, endErr error) {
	rs.waited = true
	pid := rs.cmd.Process.Pid
	exited, owned := false, true
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		terminal, err := pollGoExit(pid)
		if errors.Is(err, syscall.ECHILD) {
			owned = false
			break
		}
		if err == nil && terminal {
			exited = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !exited && owned {
		timedOut = true
		// The guard kill is decided on fresh evidence, not on an earlier
		// observation.
		terminal, err := pollGoExit(pid)
		switch {
		case errors.Is(err, syscall.ECHILD):
			owned = false
		case err != nil:
			return nil, true, errors.New("supervisor " + strconv.Itoa(pid) + " cannot be confirmed alive and unreaped (" + err.Error() + "): left unsignalled and unwaited")
		case terminal:
			exited = true
		}
	}
	if !exited && owned {
		if verr := verifyGoChildDisposition(); verr != nil {
			return nil, true, errors.New("guard kill of supervisor " + strconv.Itoa(pid) + " refused (" + verr.Error() + "): left unsignalled and unwaited")
		}
		if kerr := rs.cmd.Process.Kill(); kerr != nil {
			return nil, true, errors.New("guard kill of supervisor " + strconv.Itoa(pid) + " failed (" + kerr.Error() + "): left unwaited")
		}
	}
	return rs.cmd.Wait(), timedOut, nil
}

// exitCodeWithin observes the supervisor for up to d and then waits for it
// once; like every wait here, that final Wait depends on OS progress and has
// no bound of its own. A supervisor still running when d expires never
// reached its stop and wait path; one that died from a signal replaced its
// fatal exit status.
func (rs *rawSup) exitCodeWithin(t *testing.T, d time.Duration) int {
	t.Helper()
	err, timedOut, endErr := rs.endSequentially(d)
	if endErr != nil {
		t.Fatalf("supervisor could not be ended safely within %s: %v", d, endErr)
	}
	if timedOut {
		t.Fatalf("supervisor still running %s after its FATAL frame: it did not reach its stop and wait path", d)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() < 0 {
		t.Fatalf("supervisor ended with %q, want its fatal exit status", ee.ProcessState.String())
	}
	return exitCodeOf(t, err)
}

// assertWorkerStoppedSoon fails when the worker is still running shortly
// after the supervisor exited: the supervisor stops and reaps it before it
// leaves.
func assertWorkerStoppedSoon(t *testing.T, pid int) {
	t.Helper()
	if !processStoppedWithin(pid, fatalExitBound) {
		t.Fatalf("worker %d still running %s after the fatal exit", pid, fatalExitBound)
	}
}

// TestSupervisorRawFatalWithFullStderrPipeStopsWorker: a serve-loop FATAL
// with a live worker while the supervisor's stderr is a full pipe. A write
// to that stderr blocks forever, so the FATAL must travel on the status
// pipe only: the supervisor stops and reaps the worker and exits 125.
func TestSupervisorRawFatalWithFullStderrPipeStopsWorker(t *testing.T) {
	stderr := fullStderrPipe(t)
	t.Cleanup(func() { _ = stderr.Close() })
	rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "block", filepath.Join(t.TempDir(), "r")), nil, nil, stderr)
	started := startBlockWorker(t, rs)
	rs.writeRawCtrl(t, []byte("{not json\n"))
	rs.expectFatal(t, 3, goCauseProtocol, 0)
	if code := rs.exitCodeWithin(t, fatalExitBound); code != 125 {
		t.Fatalf("exit = %d, want 125 with a full stderr pipe", code)
	}
	assertWorkerStoppedSoon(t, started.Pid)
}

// TestSupervisorRawFatalWithBrokenStderrPipeStopsWorker: the same FATAL
// while the stderr pipe has no reader. A write to that stderr raises
// SIGPIPE and kills the supervisor before it could stop the worker, so the
// FATAL must travel on the status pipe only.
func TestSupervisorRawFatalWithBrokenStderrPipeStopsWorker(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "block", filepath.Join(t.TempDir(), "r")), nil, nil, w)
	started := startBlockWorker(t, rs)
	r.Close() // no reader is left for the supervisor's stderr
	rs.writeRawCtrl(t, []byte("{not json\n"))
	rs.expectFatal(t, 3, goCauseProtocol, 0)
	if code := rs.exitCodeWithin(t, fatalExitBound); code != 125 {
		t.Fatalf("exit = %d, want 125 with a broken stderr pipe", code)
	}
	assertWorkerStoppedSoon(t, started.Pid)
}

// TestSupervisorRawFatalWithBrokenStderrPipeKeepsExitStatus: a handshake
// FATAL (sequence 2) keeps its exit status 126 while the stderr pipe has no
// reader.
func TestSupervisorRawFatalWithBrokenStderrPipeKeepsExitStatus(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "block", ready), nil, nil, w)
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	r.Close()
	rs.writeRawCtrl(t, rawCtrl(ctrlFrame{T: ctrlFinalize, S: 1})(t))
	rs.expectFatal(t, 2, goCauseProtocol, 0)
	if code := rs.exitCodeWithin(t, fatalExitBound); code != 126 {
		t.Fatalf("exit = %d, want 126 with a broken stderr pipe", code)
	}
	assertNoWorkerStart(t, ready)
}

// TestSupervisorStderrStatic pins the diagnostic-I/O boundary of the
// supervisor at the source level: the only place the supervisor role may
// write to stderr is the activation refusal in RunSupervisorRole, before
// READY and before any worker exists. Every later FATAL is reported on the
// status pipe only - a stderr write there could block on a full pipe or
// kill the supervisor with SIGPIPE before it stops and reaps its worker.
// The built-ins print, println and panic are refused there as well.
func TestSupervisorStderrStatic(t *testing.T) {
	src, err := os.ReadFile("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "go_process_supervisor_unix.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	isIdent := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	// Parentheses are not part of a call: (println)(x) writes to stderr
	// exactly like println(x).
	unparen := func(e ast.Expr) ast.Expr {
		for {
			p, ok := e.(*ast.ParenExpr)
			if !ok {
				return e
			}
			e = p.X
		}
	}
	var bad []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name.Name == "RunSupervisorRole" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.SelectorExpr:
				if isIdent(unparen(e.X), "os") && e.Sel.Name == "Stderr" {
					bad = append(bad, fset.Position(e.Pos()).String()+": os.Stderr in "+fn.Name.Name)
				}
			case *ast.CallExpr:
				if sel, ok := unparen(e.Fun).(*ast.SelectorExpr); ok && isIdent(unparen(sel.X), "fmt") && strings.HasPrefix(sel.Sel.Name, "Fprint") {
					bad = append(bad, fset.Position(e.Pos()).String()+": fmt."+sel.Sel.Name+" in "+fn.Name.Name)
				}
				// The built-ins write straight to stderr, and a panic unwinds
				// through the stop and wait path.
				if id, ok := unparen(e.Fun).(*ast.Ident); ok && (id.Name == "print" || id.Name == "println" || id.Name == "panic") {
					bad = append(bad, fset.Position(e.Pos()).String()+": "+id.Name+" in "+fn.Name.Name)
				}
			}
			return true
		})
	}
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		if path == "log" || path == "log/slog" {
			bad = append(bad, "import "+path+" in the supervisor")
		}
	}
	if len(bad) != 0 {
		t.Fatalf("supervisor diagnostic I/O outside RunSupervisorRole:\n%s", strings.Join(bad, "\n"))
	}
}

// rawSupervisorBinary, when non-empty, is the test binary that the raw
// harness starts as the supervisor. It is empty except inside the test that
// compiles an overlaid copy of this package.
var rawSupervisorBinary string

// groupVerifyAnchor is the statement of the supervisor source that verifies
// the worker's process group after Start returned.
const groupVerifyAnchor = "\tif pgid, gerr := syscall.Getpgid(s.workerPid); gerr != nil || pgid != s.workerPid {"

// groupVerifyExitAnchor is the FATAL return of the group-verification
// branch in the supervisor source.
const groupVerifyExitAnchor = "\t\treturn s.fatalExit(goCauseInternal, errno)\n"

// buildOverlaidSupervisor compiles this package's test binary with one change
// that exists only in a temporary copy of the supervisor source: between the
// worker Start and the group verification the supervisor parks until the
// worker's exit is pending, without reaping it. The repository source is not
// modified and the product binary never contains the park; the overlaid binary
// exists only to make the real group-verification failure branch reachable
// deterministically. The anchor must be found exactly once, so a moved or
// rewritten branch fails the test instead of leaving it vacuous.
// After the branch's stop and wait the copy writes the file named by
// SR_TEST_FATAL_HOLDING and holds its fatal exit until the file named
// by SR_TEST_FATAL_RELEASE exists, so a test observes the worker after
// that wait while the supervisor is still alive. Neither change
// reaches the repository source or a product binary.
func buildOverlaidSupervisor(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(src, []byte(groupVerifyAnchor)) != 1 {
		t.Fatal("group verification anchor not found exactly once in go_process_supervisor_unix.go")
	}
	park := "\t// TEST OVERLAY ONLY: park until the worker's exit is pending.\n" +
		"\tfor i := 0; i < 5000; i++ {\n" +
		"\t\tpending, perr := pollGoExit(s.workerPid)\n" +
		"\t\tif pending || perr != nil {\n" +
		"\t\t\tbreak\n" +
		"\t\t}\n" +
		"\t\ttime.Sleep(time.Millisecond)\n" +
		"\t}\n"
	overlaid := bytes.Replace(src, []byte(groupVerifyAnchor), []byte(park+groupVerifyAnchor), 1)
	if bytes.Count(src, []byte(groupVerifyExitAnchor)) != 1 {
		t.Fatal("group verification exit anchor not found exactly once in go_process_supervisor_unix.go")
	}
	hold := "\t\t// TEST OVERLAY ONLY: report that the branch has passed its stop and\n" +
		"\t\t// wait, then hold the fatal exit until the test releases it, so the\n" +
		"\t\t// test observes the worker while the supervisor lives.\n" +
		"\t\t_ = os.WriteFile(os.Getenv(\"SR_TEST_FATAL_HOLDING\"), []byte(\"1\"), 0o600)\n" +
		"\t\tfor i := 0; i < 10000; i++ {\n" +
		"\t\t\tif _, rerr := os.Stat(os.Getenv(\"SR_TEST_FATAL_RELEASE\")); rerr == nil {\n" +
		"\t\t\t\tbreak\n" +
		"\t\t\t}\n" +
		"\t\t\ttime.Sleep(2 * time.Millisecond)\n" +
		"\t\t}\n"
	overlaid = bytes.Replace(overlaid, []byte(groupVerifyExitAnchor), []byte(hold+groupVerifyExitAnchor), 1)
	srcAbs, err := filepath.Abs("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	overlaidPath := filepath.Join(dir, "go_process_supervisor_unix.go")
	if err := os.WriteFile(overlaidPath, overlaid, 0o600); err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(dir, "overlay.json")
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {srcAbs: overlaidPath}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayPath, overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	goTool, lookErr := exec.LookPath("go")
	if lookErr != nil {
		goTool = filepath.Join(runtime.GOROOT(), "bin", "go")
		if _, statErr := os.Stat(goTool); statErr != nil {
			t.Fatalf("go tool not found: %v", lookErr)
		}
	}
	bin := filepath.Join(dir, "supervisor.test")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	buildArgs := []string{"test", "-c", "-vet=off"}
	if raceTestBuild {
		buildArgs = append(buildArgs, "-race")
	}
	buildArgs = append(buildArgs, "-overlay", overlayPath, "-o", bin, ".")
	cmd := exec.CommandContext(ctx, goTool, buildArgs...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the overlaid supervisor: %v\n%s", err, out)
	}
	return bin
}

// TestSupervisorRawGroupVerifyFailureIsFatalOnTheSessionSequence reaches the
// real group-verification failure branch of runSupervisor. The worker is
// "tree-ready": it leaves a live descendant in its own process group and
// exits at once, and the overlaid supervisor parks until that exit is
// pending. On darwin getpgid then fails with ESRCH for the exited, unreaped
// worker, so the branch must report FATAL on the session sequence (2 after
// READY 1) with cause internal and the syscall errno, stop the group it owns
// and wait once before that, and exit 126. On linux getpgid succeeds for an
// exited, unreaped child, so the normal path must run instead. The repository
// source is unchanged; only the supervisor binary of this test is overlaid.
// The overlay also holds the supervisor after that wait until the test
// releases it, so the test observes the reap and the stop before the FATAL.
func TestSupervisorRawGroupVerifyFailureIsFatalOnTheSessionSequence(t *testing.T) {
	rawSupervisorBinary = buildOverlaidSupervisor(t)
	t.Cleanup(func() { rawSupervisorBinary = "" })
	ready := filepath.Join(t.TempDir(), "r")
	var stderr bytes.Buffer
	release := filepath.Join(t.TempDir(), "release")
	holding := filepath.Join(t.TempDir(), "holding")
	rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "tree-ready", ready), []string{"SR_TEST_FATAL_RELEASE=" + release, "SR_TEST_FATAL_HOLDING=" + holding}, nil, &stderr)
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	worker, group := readyProcess(t, ready)
	child, childGroup := readyProcess(t, ready+".child")
	// No cleanup signals the group by its numeric id: the supervisor owns
	// the stop, and the descendant ends on its own after its lifetime (60 s)
	// whether or not that stop runs. Every assertion below is decided within
	// reapBound, far inside that lifetime, so the fixture's own exit can
	// never pass for the supervisor's stop.
	if group != worker || childGroup != worker {
		t.Fatalf("worker %d (group %d) and its descendant %d (group %d) must share the worker's group", worker, group, child, childGroup)
	}
	if runtime.GOOS == "darwin" {
		// The overlay parks the supervisor until the worker has exited, so
		// getpgid fails and the real branch runs; it reports when the branch
		// has passed its stop and wait and holds its FATAL.
		if !awaitFile(holding, reapBound) {
			t.Fatalf("the supervisor did not reach the hold after the group verification within %s", reapBound)
		}
		// The supervisor is alive and has not reported its FATAL, so only
		// its wait can have made the worker's entry disappear: a worker
		// that is still unreaped means the branch did not wait.
		if processEntryExists(worker) {
			t.Fatalf("worker %d is still unreaped while the supervisor holds its FATAL: the branch skipped the wait", worker)
		}
		// The stop ran before that wait: the group member is dead already,
		// although it would otherwise live for a minute.
		if !processStoppedWithin(child, reapBound) {
			t.Fatalf("group member %d is alive after the worker was reaped: the stop did not run before the wait", child)
		}
		// Only now let the supervisor report its FATAL and exit.
		if err := os.WriteFile(release, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		rs.expectFatal(t, 2, goCauseInternal, int(syscall.ESRCH))
		if code := rs.exitCodeWithin(t, fatalExitBound); code != 126 {
			t.Fatalf("supervisor exit = %d, want 126", code)
		}
	} else {
		started := rs.expectStatSeq(t, statStarted, 2, 5*time.Second)
		if started.Pid != worker {
			t.Fatalf("STARTED pid = %d, want the worker %d", started.Pid, worker)
		}
		rs.ctrlW.Close()
		if code := rs.exitCodeWithin(t, fatalExitBound); code != 125 {
			t.Fatalf("supervisor exit = %d, want 125 after the control pipe closed", code)
		}
		awaitProcessStopped(t, child)
	}
	if stderr.Len() != 0 {
		t.Fatalf("supervisor stderr = %q, want empty", stderr.String())
	}
}

// TestSupervisorGroupVerifyStatic pins the shape of the group-verification
// failure branch in runSupervisor: after READY a failed verification stops
// the owned group, waits once, and reports the FATAL through the session with
// the cause internal and the errno of the failed getpgid. The guard fails when
// one of the steps is removed or reordered, when the errno no longer comes
// from the getpgid error, or when the branch goes back to a fresh session.
// The stop and the wait must be plain statements of the branch body: a
// conditional or uncalled copy does not satisfy the guard.
func TestSupervisorGroupVerifyStatic(t *testing.T) {
	src, err := os.ReadFile("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "go_process_supervisor_unix.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	text := func(n ast.Node) string {
		return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}
	isIdent := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	callName := func(fun ast.Expr) string {
		switch f := fun.(type) {
		case *ast.Ident:
			return f.Name
		case *ast.SelectorExpr:
			if id, ok := f.X.(*ast.Ident); ok {
				return id.Name + "." + f.Sel.Name
			}
		}
		return text(fun)
	}
	var run *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "runSupervisor" && fn.Body != nil {
			run = fn
		}
	}
	if run == nil {
		t.Fatal("runSupervisor not found")
	}
	var branch *ast.IfStmt
	ast.Inspect(run.Body, func(n ast.Node) bool {
		if stmt, ok := n.(*ast.IfStmt); ok && branch == nil && stmt.Init != nil && strings.Contains(text(stmt.Init), "syscall.Getpgid") {
			branch = stmt
		}
		return true
	})
	if branch == nil {
		t.Fatal("group verification branch not found in runSupervisor")
	}
	// The branch must stop and wait unconditionally. Both are plain
	// statements of the branch body, in that order, and the body is exactly
	// the five statements below: a call moved into a condition, a switch or
	// a closure, a second copy, or a discarded errno no longer matches.
	body := branch.Body.List
	shape := func() string {
		var parts []string
		for _, stmt := range body {
			parts = append(parts, strings.Join(strings.Fields(text(stmt)), " "))
		}
		return strings.Join(parts, " | ")
	}
	want := []string{
		"s.groupStop()",
		"s.soleWaitAndReport()",
		"errno := 0",
		"if gerr != nil { errno = int(errnoOf(gerr)) }",
		"return s.fatalExit(goCauseInternal, errno)",
	}
	if branch.Else != nil {
		t.Fatalf("group verification branch must not have an else: %s", shape())
	}
	if len(body) != len(want) {
		t.Fatalf("group verification failure branch has %d statements, want %d: %s", len(body), len(want), shape())
	}
	for i, stmt := range body {
		if got := strings.Join(strings.Fields(text(stmt)), " "); got != want[i] {
			t.Fatalf("group verification statement %d = %q, want %q (branch: %s)", i+1, got, want[i], shape())
		}
	}
	// The stop and the wait are plain calls of the session, and the FATAL
	// carries the errno that the getpgid error produced.
	direct := func(stmt ast.Stmt) *ast.CallExpr {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			return nil
		}
		call, _ := expr.X.(*ast.CallExpr)
		return call
	}
	if call := direct(body[0]); call == nil || len(call.Args) != 0 || callName(call.Fun) != "s.groupStop" {
		t.Fatalf("group verification must stop first with a plain s.groupStop()")
	}
	if call := direct(body[1]); call == nil || len(call.Args) != 0 || callName(call.Fun) != "s.soleWaitAndReport" {
		t.Fatalf("group verification must wait once with a plain s.soleWaitAndReport()")
	}
	ret, ok := body[4].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		t.Fatalf("group verification must end with return s.fatalExit(goCauseInternal, errno)")
	}
	call, _ := ret.Results[0].(*ast.CallExpr)
	if call == nil || len(call.Args) != 2 || !isIdent(call.Args[0], "goCauseInternal") || !isIdent(call.Args[1], "errno") {
		t.Fatalf("group verification must end with return s.fatalExit(goCauseInternal, errno)")
	}
}
