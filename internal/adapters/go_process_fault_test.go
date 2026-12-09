//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Runtime coverage for the observation fault branches (F03-IR-03 / RR-8),
// the supervisor mirror of fatal signals (F03-IR-06), and the bounded
// post-cancel wait (F03-IR-05). The fault env (supFaultEnv) is unreachable
// in production: production supervisors carry exactly the three
// supervisorRoleEnv entries and nothing else.

// TestSupervisorRawObserveECHILD drives the real supervisor into the ECHILD
// branch: ownership is lost, so the supervisor must not signal the worker
// after the loss, must report the loss without claiming a reap, and must
// exit 125.
func TestSupervisorRawObserveECHILD(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	cfg := fixtureWorkerConfig(t, "block", ready)
	rs := startRawSupervisorEnv(t, cfg, []string{supFaultEnv + "=observe-echild"})
	rs.expectStat(t, statReady, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	started := rs.expectStat(t, statStarted, 5*time.Second)
	workerPid := started.Pid

	fatal := rs.expectStat(t, statFatal, 5*time.Second)
	if fatal.Cause != goCauseECHILD || !errors.Is(syscall.Errno(fatal.Errno), syscall.ECHILD) {
		t.Fatalf("fatal = %+v, want echild/ECHILD", fatal)
	}
	// No signal after ownership loss: the blocked worker must still be
	// alive after the FATAL report. An illegal group stop would have killed
	// it immediately.
	time.Sleep(300 * time.Millisecond)
	if !processRunning(workerPid) {
		t.Fatal("worker died after ECHILD loss: supervisor signaled without authority")
	}

	// The hygiene wait returns when the worker self-exits (~4s fixture).
	complete := rs.expectStat(t, statComplete, 10*time.Second)
	if complete.Echild != true || complete.Reaped != false || complete.Cause != goCauseECHILD {
		t.Fatalf("complete = %+v, want echild=true reaped=false cause=echild", complete)
	}
	if code := exitCodeOf(t, rs.waitExit(t)); code != 125 {
		t.Fatalf("supervisor exit = %d, want 125", code)
	}
	awaitProcessStopped(t, workerPid)
}

// TestSupervisorRawObserveError drives the real supervisor into the
// observer-error branch: ownership is retained, so the group is stopped
// while authority holds, the worker is collected, and the supervisor
// self-terminates with the mirrored signal.
func TestSupervisorRawObserveError(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "r")
	cfg := fixtureWorkerConfig(t, "block", ready)
	rs := startRawSupervisorEnv(t, cfg, []string{supFaultEnv + "=observe-error"})
	rs.expectStat(t, statReady, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	started := rs.expectStat(t, statStarted, 5*time.Second)
	workerPid := started.Pid

	fatal := rs.expectStat(t, statFatal, 5*time.Second)
	if fatal.Cause != goCauseObserver || syscall.Errno(fatal.Errno) != syscall.EIO {
		t.Fatalf("fatal = %+v, want observer/EIO", fatal)
	}
	complete := rs.expectStat(t, statComplete, 10*time.Second)
	if complete.Cause != goCauseObserver || complete.Reaped != true || complete.Signaled != true || complete.Signal != int(syscall.SIGKILL) {
		t.Fatalf("complete = %+v, want observer kill-mirrored collection", complete)
	}
	// The supervisor dies by its mirrored SIGKILL.
	waitErr := rs.waitExit(t)
	var ee *exec.ExitError
	if !errors.As(waitErr, &ee) {
		t.Fatalf("supervisor wait = %v, want ExitError", waitErr)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("supervisor exit status = %v, want SIGKILL", waitErr)
	}
	awaitProcessStopped(t, workerPid)
}

// signalFixture builds a supervised fixture command that dies natively by
// sig (F03-IR-06).
func signalFixture(t *testing.T, ctx context.Context, sig syscall.Signal, ready string) *exec.Cmd {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := newGoProcess(ctx)
	cmd.Path = bin
	cmd.Args = []string{bin, "-test.run=^TestGoProcessFixture$"}
	cmd.Env = append(os.Environ(),
		"STATERIPPLE_PROCESS_FIXTURE=signal-fatal",
		"STATERIPPLE_PROCESS_SIGNAL="+strconv.Itoa(int(sig)),
		"STATERIPPLE_PROCESS_READY="+ready)
	return cmd
}

// TestGoProcessMirrorFatalSignals pins the F03-IR-06 contract for the full
// 17-signal set measured by the independent re-review (KILL, TERM, INT,
// HUP, ABRT, QUIT, PIPE, SEGV, USR1, USR2, BUS, TRAP, ALRM, SYS, XCPU,
// VTALRM, PROF): a worker that dies by a fatal signal the Go runtime would
// normally intercept is mirrored by the supervisor — which resets the
// disposition before its self-kill — and classifies in the parent as an
// ordinary *exec.ExitError carrying the signal identity, byte for byte the
// classification a direct exec of the same crashing process produces.
// Before the fix these all surfaced as fatal mirror mismatches. The table
// is re-verified after the F03-RR-02 Darwin sigaction ABI fix (24-byte
// struct __sigaction) and the F03-RR-03 RLIMIT_CORE suppression, which must
// not change the classification of any signal.
func TestGoProcessMirrorFatalSignals(t *testing.T) {
	signals := []syscall.Signal{
		syscall.SIGKILL,
		syscall.SIGTERM,
		syscall.SIGINT,
		syscall.SIGHUP,
		syscall.SIGABRT,
		syscall.SIGQUIT,
		syscall.SIGPIPE,
		syscall.SIGSEGV,
		syscall.SIGUSR1,
		syscall.SIGUSR2,
		syscall.SIGBUS,
		syscall.SIGTRAP,
		syscall.SIGALRM,
		syscall.SIGSYS,
		syscall.SIGXCPU,
		syscall.SIGVTALRM,
		syscall.SIGPROF,
	}
	for _, sig := range signals {
		t.Run(signalName(sig), func(t *testing.T) {
			ready := filepath.Join(t.TempDir(), "r")

			// Supervised path.
			ctx := context.Background()
			cmd := signalFixture(t, ctx, sig, ready)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			start := time.Now()
			err := runGoProcess(ctx, cmd)
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("mirror took %v", elapsed)
			}
			var geo *goExecutionError
			if errors.As(err, &geo) {
				t.Fatalf("signal death classified fatal: %v", err)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("err = %v (%T), want *exec.ExitError", err, err)
			}
			ws, ok := ee.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != sig {
				t.Fatalf("supervised exit status = %v, want %v", err, sig)
			}

			// Direct-exec control: identical classification without the
			// supervisor.
			direct := signalFixture(t, ctx, sig, filepath.Join(t.TempDir(), "rd"))
			derr := direct.Run()
			var dee *exec.ExitError
			if !errors.As(derr, &dee) {
				t.Fatalf("direct err = %v (%T), want *exec.ExitError", derr, derr)
			}
			dws, ok := dee.Sys().(syscall.WaitStatus)
			if !ok || !dws.Signaled() || dws.Signal() != sig {
				t.Fatalf("direct exit status = %v, want %v", derr, sig)
			}
		})
	}
}

func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGBUS:
		return "SIGBUS"
	case syscall.SIGPIPE:
		return "SIGPIPE"
	case syscall.SIGUSR1:
		return "SIGUSR1"
	case syscall.SIGUSR2:
		return "SIGUSR2"
	case syscall.SIGALRM:
		return "SIGALRM"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGTRAP:
		return "SIGTRAP"
	case syscall.SIGSYS:
		return "SIGSYS"
	case syscall.SIGXCPU:
		return "SIGXCPU"
	case syscall.SIGVTALRM:
		return "SIGVTALRM"
	case syscall.SIGPROF:
		return "SIGPROF"
	default:
		return strconv.Itoa(int(sig))
	}
}

// TestGoProcessCancelWithStoppedSupervisorIsBounded pins the F03-IR-05 fix:
// after a cancellation that a SIGSTOPped supervisor cannot serve, the wait
// for progress is bounded by the post-cancel bound (goSupCompleteDeadline
// from the cancel), then the pipe deadline, then the sequential guard — not
// the full idle budget (~360s) the pre-fix path waited out.
func TestGoProcessCancelWithStoppedSupervisorIsBounded(t *testing.T) {
	origComplete, origGuard := goSupCompleteDeadline, goSupWaitGuard
	goSupCompleteDeadline, goSupWaitGuard = 600*time.Millisecond, 800*time.Millisecond
	origHook := testHookSupStarted
	supPids := make(chan int, 1)
	testHookSupStarted = func(pid int) {
		select {
		case supPids <- pid:
		default:
		}
	}
	t.Cleanup(func() {
		goSupCompleteDeadline, goSupWaitGuard = origComplete, origGuard
		testHookSupStarted = origHook
	})

	ready := filepath.Join(t.TempDir(), "r")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := processFixture(t, ctx, "block", ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- runGoProcess(ctx, cmd) }()

	supPid := <-supPids
	workerPid, _ := readyProcess(t, ready)
	if err := syscall.Kill(supPid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	cancel()

	select {
	case err := <-done:
		var geo *goExecutionError
		if !errors.As(err, &geo) || !errors.Is(err, errSupIPC) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want fatal goExecutionError wrapping errSupIPC and cancel", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("cancel with stopped supervisor not bounded")
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("cancel path took %v", elapsed)
	}
	if processRunning(supPid) {
		t.Fatal("supervisor still alive after guard kill")
	}
	// The worker is never signaled by the parent (G5): it self-exits.
	awaitProcessStopped(t, workerPid)
}
