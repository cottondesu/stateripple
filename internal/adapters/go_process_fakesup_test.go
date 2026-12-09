//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// F03-IR-04 regression coverage: the parent must treat an anomalous COMPLETE
// frame (a cause, an ECHILD marker, an echild+reaped contradiction, a
// not-collected report, or a duplicate) as fatal on its own — never as
// success — regardless of whether a FATAL frame preceded it. A conforming
// valid COMPLETE stays accepted as ordinary completion.
//
// The harness drives the parent-side session (supSpawn.run) against scripted
// stat frames instead of a real supervisor, so every matrix row isolates the
// parent's classification logic from the supervisor's behavior.

// fakeSupSession wires a supSpawn to scripted stat frames.
type fakeSupSession struct {
	t      *testing.T
	statW  *os.File
	out    *goProcessOutput
	stderr *goProcessOutput
	s      *supSpawn
	seq    int
}

func startFakeSup(t *testing.T) *fakeSupSession {
	t.Helper()
	ctrlR, ctrlW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	statR, statW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Drain control frames; the fake ignores them.
	go func() {
		var buf [512]byte
		for {
			if _, err := ctrlR.Read(buf[:]); err != nil {
				ctrlR.Close()
				return
			}
		}
	}()

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A real short-lived child stands in for the supervisor process: it
	// exits immediately and stays a zombie until the session's final wait
	// collects it (exit 0 mirrors a valid COMPLETE).
	dummy := exec.Command(bin, "-test.run=^$")
	if err := dummy.Start(); err != nil {
		t.Fatal(err)
	}

	out, err := newGoProcessOutput(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := newGoProcessOutput(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s := &supSpawn{
		cmd:      dummy,
		ctrlW:    ctrlW,
		statR:    statR,
		owner:    newGoOwner(),
		ctrlOpen: true,
	}
	s.owner.startSuccess()
	t.Cleanup(func() {
		ctrlW.Close()
		statW.Close()
		out.close()
		stderr.close()
	})
	return &fakeSupSession{t: t, statW: statW, out: out, stderr: stderr, s: s}
}

func (f *fakeSupSession) send(frame statFrame) {
	f.t.Helper()
	f.seq++
	frame.S = f.seq
	if err := writeSupFrame(f.statW, &frame, time.Second); err != nil {
		f.t.Fatalf("send stat %s: %v", frame.T, err)
	}
}

// finish closes the worker-output pipe ends (the copiers' EOF) and the stat
// write end (the supervisor-exit EOF) and returns the session's
// classification.
func (f *fakeSupSession) finish(ctx context.Context) error {
	f.out.writer.Close()
	f.stderr.writer.Close()
	// A real supervisor exits right after its last stat frame; emulate the
	// process exit so run() observes a clean stat EOF.
	_ = f.statW.Close()
	done := make(chan error, 1)
	go func() { done <- f.s.run(ctx, f.out, f.stderr) }()
	select {
	case err := <-done:
		return err
	case <-time.After(8 * time.Second):
		f.t.Fatal("fake sup session did not finish")
		return nil
	}
}

func TestGoProcessFakeSupCompleteMatrix(t *testing.T) {
	validComplete := statFrame{T: statComplete, Reaped: true, Exited: true, Code: 0}
	cases := []struct {
		name string
		// tail frames after ready/started/exit_observed
		tail []statFrame
		// fatal: want goExecutionError; otherwise want nil (success)
		fatal bool
		// check inspects the classified error
		check func(t *testing.T, err error)
	}{
		{
			name:  "valid-complete-is-success",
			tail:  []statFrame{validComplete},
			fatal: false,
		},
		{
			name: "cause-without-fatal-is-fatal",
			tail: []statFrame{
				{T: statComplete, Cause: goCauseObserver, Errno: int(syscall.EIO), Reaped: true, Exited: true, Code: 0},
			},
			fatal: true,
			check: func(t *testing.T, err error) {
				var se *os.SyscallError
				if !errors.As(err, &se) || se.Syscall != "observe Go exit" {
					t.Fatalf("cause identity lost: %v", err)
				}
			},
		},
		{
			name: "echild-without-fatal-is-fatal",
			tail: []statFrame{
				{T: statComplete, Cause: goCauseECHILD, Echild: true, Reaped: false},
			},
			fatal: true,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, syscall.ECHILD) {
					t.Fatalf("echild identity lost: %v", err)
				}
			},
		},
		{
			name: "cause-and-echild-is-fatal",
			tail: []statFrame{
				{T: statComplete, Cause: goCauseECHILD, Echild: true, Reaped: false},
			},
			fatal: true,
		},
		{
			name: "echild-and-reaped-is-contradiction",
			tail: []statFrame{
				{T: statComplete, Echild: true, Reaped: true, Exited: true, Code: 0},
			},
			fatal: true,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errSupProtocol) || !strings.Contains(err.Error(), "contradictory") {
					t.Fatalf("contradiction not reported: %v", err)
				}
			},
		},
		{
			name:  "duplicate-complete-is-fatal",
			tail:  []statFrame{validComplete, validComplete},
			fatal: true,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errSupProtocol) || !strings.Contains(err.Error(), "duplicate") {
					t.Fatalf("duplicate not reported: %v", err)
				}
			},
		},
		{
			name: "fatal-then-cause-complete-stays-fatal",
			tail: []statFrame{
				{T: statFatal, Cause: goCauseObserver, Errno: int(syscall.EIO)},
				{T: statComplete, Cause: goCauseObserver, Errno: int(syscall.EIO), Reaped: true, Exited: true, Code: 0},
			},
			fatal: true,
		},
		{
			name: "valid-complete-then-fatal-is-fatal",
			tail: []statFrame{
				validComplete,
				{T: statFatal, Cause: goCauseIPC},
			},
			fatal: true,
		},
		{
			name: "not-collected-complete-is-fatal",
			tail: []statFrame{
				{T: statComplete, Reaped: false},
			},
			fatal: true,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errSupProtocol) || !strings.Contains(err.Error(), "not collected") {
					t.Fatalf("not-collected not reported: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeSup(t)
			f.send(statFrame{T: statReady})
			f.send(statFrame{T: statStarted, Pid: 4242})
			f.send(statFrame{T: statExitObserved})
			for _, frame := range tc.tail {
				f.send(frame)
			}
			err := f.finish(context.Background())
			if tc.fatal {
				var geo *goExecutionError
				if !errors.As(err, &geo) {
					t.Fatalf("err = %v (%T), want fatal goExecutionError", err, err)
				}
				if tc.check != nil {
					tc.check(t, err)
				}
			} else if err != nil {
				t.Fatalf("valid complete classified fatal: %v", err)
			}
		})
	}
}

// TestGoProcessFakeSupTruncatedStatIsFatal pins the reader behavior when the
// stat stream dies mid-frame: a partial line followed by EOF is a protocol
// failure, never a silent success.
func TestGoProcessFakeSupTruncatedStatIsFatal(t *testing.T) {
	f := startFakeSup(t)
	f.send(statFrame{T: statReady})
	f.send(statFrame{T: statStarted, Pid: 4242})
	f.send(statFrame{T: statExitObserved})
	// Partial frame, then close the stat pipe.
	if err := f.statW.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.statW.Write([]byte(`{"t":"complete","s":4,"reaped":tr`)); err != nil {
		t.Fatal(err)
	}
	f.statW.Close()

	f.out.writer.Close()
	f.stderr.writer.Close()
	done := make(chan error, 1)
	go func() { done <- f.s.run(context.Background(), f.out, f.stderr) }()
	select {
	case err := <-done:
		var geo *goExecutionError
		if !errors.As(err, &geo) {
			t.Fatalf("err = %v (%T), want fatal goExecutionError", err, err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("truncated stat session did not finish")
	}
}
