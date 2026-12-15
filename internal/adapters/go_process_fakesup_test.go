//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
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

// sendRaw writes a stat frame with the sequence the caller supplies, so a
// test can replay a duplicate or a gap.
func (f *fakeSupSession) sendRaw(frame statFrame) {
	f.t.Helper()
	if err := writeSupFrame(f.statW, &frame, time.Second); err != nil {
		f.t.Fatalf("send raw stat %s: %v", frame.T, err)
	}
}

// TestGoProcessFakeSupFatalSequenceAtHandshake pins the parent side of the
// FATAL sequence rule: a FATAL that continues the status sequence (READY 1,
// FATAL 2) is classified by its cause, while a FATAL that repeats or skips a
// sequence number is a sequence violation on its own, whatever its cause.
func TestGoProcessFakeSupFatalSequenceAtHandshake(t *testing.T) {
	cases := []struct {
		name  string
		fatal statFrame
		check func(t *testing.T, err error)
	}{
		{
			name:  "fatal-with-sequence-2-is-classified-by-cause",
			fatal: statFrame{T: statFatal, S: 2, Cause: goCauseInternal, Errno: int(syscall.ESRCH)},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errSupProtocol) {
					t.Fatalf("internal cause: %v", err)
				}
				if strings.Contains(err.Error(), "sequence") {
					t.Fatalf("in-sequence fatal reported as a sequence violation: %v", err)
				}
			},
		},
		{
			name:  "ipc-cause-with-sequence-2-keeps-its-identity",
			fatal: statFrame{T: statFatal, S: 2, Cause: goCauseIPC},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errSupIPC) {
					t.Fatalf("ipc cause: %v", err)
				}
			},
		},
		{
			name:  "fatal-repeating-sequence-1-is-a-sequence-violation",
			fatal: statFrame{T: statFatal, S: 1, Cause: goCauseInternal},
			check: func(t *testing.T, err error) {
				if !strings.Contains(err.Error(), "sequence 1, want 2") {
					t.Fatalf("duplicate sequence not reported: %v", err)
				}
			},
		},
		{
			name:  "fatal-skipping-to-sequence-3-is-a-sequence-violation",
			fatal: statFrame{T: statFatal, S: 3, Cause: goCauseInternal},
			check: func(t *testing.T, err error) {
				if !strings.Contains(err.Error(), "sequence 3, want 2") {
					t.Fatalf("sequence gap not reported: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeSup(t)
			f.send(statFrame{T: statReady})
			f.sendRaw(tc.fatal)
			err := f.finish(context.Background())
			var geo *goExecutionError
			if !errors.As(err, &geo) {
				t.Fatalf("err = %v (%T), want fatal goExecutionError", err, err)
			}
			tc.check(t, err)
		})
	}
}

// TestGoProcessFakeSupStatusSequenceAfterStarted pins the parent side once
// READY (1) and STARTED (2) were accepted: the next status frame must carry
// sequence 3. A duplicate or a gap is never taken as the frame it claims to
// be; the run loop classifies it as an IPC loss, closes the control pipe and
// fails closed. Only the handshake waits keep the sequence text; after
// STARTED the loop reports the IPC loss itself.
func TestGoProcessFakeSupStatusSequenceAfterStarted(t *testing.T) {
	cases := []struct {
		name string
		next statFrame
	}{
		{"duplicate-status-sequence", statFrame{T: statExitObserved, S: 2}},
		{"status-sequence-gap", statFrame{T: statExitObserved, S: 4}},
		{"duplicate-complete-sequence", statFrame{T: statComplete, S: 2, Reaped: true, Exited: true, Code: 0}},
		{"complete-sequence-gap", statFrame{T: statComplete, S: 4, Reaped: true, Exited: true, Code: 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeSup(t)
			f.send(statFrame{T: statReady})
			f.send(statFrame{T: statStarted, Pid: 4242})
			f.sendRaw(tc.next)
			err := f.finish(context.Background())
			var geo *goExecutionError
			if !errors.As(err, &geo) {
				t.Fatalf("err = %v (%T), want fatal goExecutionError", err, err)
			}
			if !errors.Is(err, errSupIPC) {
				t.Fatalf("out-of-sequence status frame not rejected as an IPC loss: %v", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Parent-side observation of supervisor status frames (test hook).
// ---------------------------------------------------------------------------

// supFatalCauseCode keeps a printed cause to the protocol's own constants.
func supFatalCauseCode(cause string) string {
	switch cause {
	case goCauseECHILD, goCauseObserver, goCauseIPC, goCauseProtocol, goCauseInternal:
		return cause
	}
	return "other"
}

// formatSupFatalLine renders a FATAL status frame for the test log. Only
// fatal frames are rendered, and only with numbers and the protocol's own
// words: never frame text, arguments or environment values.
func formatSupFatalLine(f statFrame, seqErr error) string {
	if f.T != statFatal {
		return ""
	}
	state := "yes"
	if seqErr != nil {
		state = "no"
	}
	return fmt.Sprintf("sup-fatal-frame: s=%d cause=%s errno=%d accepted=%s", f.S, supFatalCauseCode(f.Cause), f.Errno, state)
}

// printSupFatalFrame is the test-only default of testHookSupFrame: one line
// per FATAL frame on the test binary's stderr, so a fatal supervisor
// decision - its sequence, its cause and the errno that carries the group
// verification result - survives in the test output and in a preserved
// first-failure stream. The parent writes the line; the supervisor itself
// never writes to stderr once a session exists.
// supFatalSeen records every frame the default hook observed, guarded by
// a mutex: the status reader goroutine calls the hook, so tests read this
// record instead of replacing the hook while a reader may still run.
var supFatalSeen = struct {
	sync.Mutex
	lines []string
}{}

func printSupFatalFrame(f statFrame, seqErr error) {
	line := formatSupFatalLine(f, seqErr)
	state := "accepted"
	if seqErr != nil {
		state = "rejected"
	}
	supFatalSeen.Lock()
	supFatalSeen.lines = append(supFatalSeen.lines, fmt.Sprintf("%s/%d/%s", f.T, f.S, state))
	if line != "" {
		supFatalSeen.lines[len(supFatalSeen.lines)-1] += " " + line
	}
	supFatalSeen.Unlock()
	if line != "" {
		fmt.Fprintln(os.Stderr, line)
	}
}

func init() { testHookSupFrame = printSupFatalFrame }

// TestGoProcessFakeSupFrameHookObservesFatalFrames pins the parent-side
// seam: the status reader hands every decoded frame to testHookSupFrame,
// accepted or rejected by the sequence check, before the run loop acts on
// it. The default hook renders FATAL frames only, with fixed words.
func TestGoProcessFakeSupFrameHookObservesFatalFrames(t *testing.T) {
	cases := []struct {
		name  string
		fatal statFrame
		seen  string
	}{
		{
			name:  "accepted-fatal-keeps-its-cause-and-errno",
			fatal: statFrame{T: statFatal, S: 2, Cause: goCauseInternal, Errno: int(syscall.ESRCH)},
			seen:  "ready/1/accepted fatal/2/accepted sup-fatal-frame: s=2 cause=internal errno=3 accepted=yes",
		},
		{
			name:  "rejected-fatal-is-reported-with-its-sequence-error",
			fatal: statFrame{T: statFatal, S: 1, Cause: goCauseIPC},
			seen:  "ready/1/accepted fatal/1/rejected sup-fatal-frame: s=1 cause=ipc errno=0 accepted=no",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeSup(t)
			// The hook itself stays installed; only its record is reset.

			supFatalSeen.Lock()

			supFatalSeen.lines = nil

			supFatalSeen.Unlock()
			f.sendRaw(statFrame{T: statReady, S: 1})
			f.sendRaw(tc.fatal)
			err := f.finish(context.Background())
			var geo *goExecutionError
			if !errors.As(err, &geo) {
				t.Fatalf("err = %v (%T), want fatal goExecutionError", err, err)
			}
			supFatalSeen.Lock()
			got := strings.Join(supFatalSeen.lines, " ")
			supFatalSeen.Unlock()
			if got != tc.seen {
				t.Fatalf("hook observed %q, want %q", got, tc.seen)
			}
		})
	}
	t.Run("non-fatal-frames-and-unknown-causes-print-no-input-text", func(t *testing.T) {
		if got := formatSupFatalLine(statFrame{T: statReady, S: 1}, nil); got != "" {
			t.Fatalf("non-fatal frame rendered %q, want nothing", got)
		}
		got := formatSupFatalLine(statFrame{T: statFatal, S: 2, Cause: "arbitrary text"}, nil)
		if want := "sup-fatal-frame: s=2 cause=other errno=0 accepted=yes"; got != want {
			t.Fatalf("unknown cause rendered %q, want %q", got, want)
		}
	})
}
