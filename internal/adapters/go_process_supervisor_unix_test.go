//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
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
		// detail is the exact detail field of the fatal diagnostic line.
		detail string
	}{
		{name: "unknown-frame-type", line: rawCtrl(ctrlFrame{T: "bogus", S: 1}),
			detail: `start-frame-type: bogus`},
		// The decode error text is not pinned: the case pins its site.
		{name: "malformed-json", line: func(*testing.T) []byte { return []byte("{not json\n") },
			detail: `await-start: `},
		{name: "wrong-state-finalize", line: rawCtrl(ctrlFrame{T: ctrlFinalize, S: 1}),
			detail: `start-frame-type: finalize`},
		// A START whose first frame carries sequence 2 is a gap, not a
		// duplicate: the control sequence starts at 1.
		{name: "start-first-frame-gap", line: rawCtrl(ctrlFrame{T: ctrlStart, S: 2}),
			detail: `start-sequence: supervisor protocol violation: sequence 2, want 1`},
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
			// The diagnostic names the phase (the START handshake) and the
			// site, and shows that no worker exists yet.
			want := `worker_started=false wait_requests=0 wait_returns=0 reaped=false worker_age=n/a stat_write_failed=false phase=start worker_exit=n/a detail="` + tc.detail
			if !strings.Contains(stderr.String(), want) {
				t.Fatalf("fatal diagnostic = %q, want it to contain %q", stderr.String(), want)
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
	want := `stateripple: supervisor fatal: seq=1 cause=protocol errno=0 worker_started=false wait_requests=0 wait_returns=0 reaped=false worker_age=n/a stat_write_failed=false phase=pre-ready worker_exit=n/a detail=""`
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("fatal diagnostic = %q, want it to contain %q", stderr.String(), want)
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
			// The diagnostic line follows the frame on stderr, so it is read
			// after the supervisor wait returned. The serve loop sends the
			// frame before it stops and waits: the worker is started but not
			// yet waited at that point.
			want := `seq=3 cause=protocol errno=0 worker_started=true wait_requests=0 wait_returns=0 reaped=false worker_age=`
			if !strings.Contains(stderr.String(), want) {
				t.Fatalf("fatal diagnostic = %q, want it to contain %q", stderr.String(), want)
			}
			if want := `stat_write_failed=false phase=serve worker_exit=n/a detail=""`; !strings.Contains(stderr.String(), want) {
				t.Fatalf("fatal diagnostic = %q, want it to contain %q", stderr.String(), want)
			}
		})
	}
}

// TestSupervisorRawWorkerExitedBeforeGroupVerification drives the
// exited-but-unreaped worker deterministically through the test-only fault
// SR_F03_TEST_FAULT=exit-before-verify. The kernel semantics differ:
//   - darwin: getpgid(2) on an exited-unreaped child fails with ESRCH, the
//     group verification fails and the supervisor fails closed (126) after
//     its single wait;
//   - linux: a zombie keeps its process group, verification passes and the
//     already-exited worker completes normally.
//
// Either way the worker is collected exactly once: the diagnostic line shows
// one wait request and one return with the worker reaped.
func TestSupervisorRawWorkerExitedBeforeGroupVerification(t *testing.T) {
	var stderr bytes.Buffer
	rs := startRawSupervisorOpt(t, fixtureWorkerConfig(t, "success", filepath.Join(t.TempDir(), "r")),
		[]string{supFaultEnv + "=exit-before-verify"}, nil, &stderr)
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	if runtime.GOOS == "darwin" {
		rs.expectFatal(t, 2, goCauseInternal, int(syscall.ESRCH))
		if code := exitCodeOf(t, rs.waitExit(t)); code != 126 {
			t.Fatalf("group-verification fatal exit = %d, want 126", code)
		}
	} else {
		started := rs.expectStatSeq(t, statStarted, 2, 5*time.Second)
		if started.Pid <= 1 {
			t.Fatalf("started pid = %d", started.Pid)
		}
		rs.expectStatSeq(t, statExitObserved, 3, 5*time.Second)
		rs.sendCtrl(t, ctrlFinalize, false)
		complete := rs.expectStatSeq(t, statComplete, 4, 5*time.Second)
		if !complete.Reaped || !complete.Exited || complete.Code != 0 {
			t.Fatalf("complete = %+v", complete)
		}
		if code := exitCodeOf(t, rs.waitExit(t)); code != 0 {
			t.Fatalf("exit-before-verify exit = %d, want 0 (worker mirror)", code)
		}
	}
	line := stderr.String()
	if runtime.GOOS == "darwin" {
		t.Logf("supervisor diagnostic: %s", strings.TrimSpace(line))
		for _, want := range []string{
			`stateripple: supervisor fatal: seq=2 cause=internal errno=3 worker_started=true wait_requests=1 wait_returns=1 reaped=true`,
			`stat_write_failed=false phase=verify worker_exit=exited:0 detail="group-verify: pgid=`,
			// pgid is the kernel's answer for an exited-unreaped child; the
			// errno and the timing are what the root-cause triage needs.
			` pgid_errno=3 start_to_verify=`,
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("fatal diagnostic = %q, want it to contain %q", line, want)
			}
		}
	} else if line != "" {
		t.Fatalf("supervisor stderr = %q, want empty on the normal path", line)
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
	s.startedAt = time.Now()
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
