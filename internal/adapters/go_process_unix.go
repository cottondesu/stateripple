//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// newGoProcess is the worker specification seam retained by the adopted
// implementation plan: the command it describes is never started here. Its
// resolved path, argv, environment, and directory are transferred verbatim to
// the private supervisor, which becomes the worker's exclusive owner.
func newGoProcess(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(context.WithoutCancel(ctx), "go", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = goWaitDelay
	return cmd
}

// testHookSupStarted is invoked with the supervisor pid after a successful
// supervisor start. It is nil in production and set only by tests.
var testHookSupStarted func(pid int)

// testHookSupFrame, when non-nil, receives every status frame decoded by
// the status reader together with the sequence error that rejected it
// (nil for an accepted frame). It is nil in production and set only by
// tests; it runs on the status reader goroutine and must not block.
var testHookSupFrame func(f statFrame, seqErr error)

// observeStatFrame hands a decoded status frame to the test hook.
func observeStatFrame(f statFrame, seqErr error) {
	if testHookSupFrame != nil {
		testHookSupFrame(f, seqErr)
	}
}

// runGoProcess executes the worker described by cmd under the private
// supervisor protocol. The parent owns the supervisor process exclusively;
// the supervisor owns the worker exclusively.
func runGoProcess(ctx context.Context, cmd *exec.Cmd) (result error) {
	if err := ctx.Err(); err != nil {
		return &goExecutionError{err}
	}
	if cmd.Err != nil {
		return &goExecutionError{cmd.Err}
	}
	out, err := newGoProcessOutput(cmd.Stdout)
	if err != nil {
		return &goExecutionError{err}
	}
	defer out.close()
	stderr, err := newGoProcessOutput(cmd.Stderr)
	if err != nil {
		return &goExecutionError{err}
	}
	defer stderr.close()

	session, err := startSupervisor(out.writer, stderr.writer, cmd)
	if err != nil {
		return &goExecutionError{errors.Join(ctx.Err(), err)}
	}
	return session.run(ctx, out, stderr)
}

// supSpawn is the parent-side supervisor session.
type supSpawn struct {
	cmd       *exec.Cmd // supervisor: the parent's direct child
	ctrlW     *os.File
	statR     *os.File
	owner     *goOwner
	statSeq   goSupSeq
	ctrlSeq   int
	ctrlOpen  bool
	workerPid int
}

type statEvent struct {
	frame statFrame
	err   error
	// eof marks a clean read-side EOF on the stat pipe: the supervisor's
	// stdout closed. It is distinct from err: whether EOF is fatal depends
	// on how far the protocol progressed, which only the run loop knows.
	eof bool
}

func startSupervisor(stdoutW, stderrW *os.File, spec *exec.Cmd) (*supSpawn, error) {
	ctrlR, ctrlW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	statR, statW, err := os.Pipe()
	if err != nil {
		ctrlR.Close()
		ctrlW.Close()
		return nil, err
	}
	configR, configW, err := os.Pipe()
	if err != nil {
		ctrlR.Close()
		ctrlW.Close()
		statR.Close()
		statW.Close()
		return nil, err
	}
	selfBin, err := os.Executable()
	if err != nil {
		ctrlR.Close()
		ctrlW.Close()
		statR.Close()
		statW.Close()
		configR.Close()
		configW.Close()
		return nil, err
	}
	nonce, err := newSupervisorNonce()
	if err != nil {
		ctrlR.Close()
		ctrlW.Close()
		statR.Close()
		statW.Close()
		configR.Close()
		configW.Close()
		return nil, err
	}
	scmd := exec.Command(selfBin)
	scmd.Stdin = ctrlR
	scmd.Stdout = statW
	// fd1 (stdout) is the stat protocol stream. fd2 (stderr) is discarded in
	// normal builds so stray output never leaks into user terminals; race
	// builds inherit the parent's stderr instead so GORACE reports stay
	// visible for evidence collection (F03-IR-07).
	scmd.Stderr = supStderrDest
	scmd.Env = supervisorRoleEnv(nonce)
	scmd.ExtraFiles = []*os.File{configR, stdoutW, stderrW} // fds 3, 4, 5
	scmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := scmd.Start(); err != nil {
		ctrlR.Close()
		ctrlW.Close()
		statR.Close()
		statW.Close()
		configR.Close()
		configW.Close()
		return nil, err
	}
	goSupSpawned.Add(1)
	if testHookSupStarted != nil {
		testHookSupStarted(scmd.Process.Pid)
	}
	// The parent holds only its own ends after the child duplicated them.
	ctrlR.Close()
	statW.Close()
	configR.Close()
	// The worker-output write ends were transferred to the supervisor via
	// ExtraFiles; the parent must drop its copies so the pipes reach EOF as
	// soon as the worker (and the supervisor, after worker start) exit.
	// The caller's deferred output closes tolerate the double close.
	stdoutW.Close()
	stderrW.Close()
	s := &supSpawn{
		cmd:      scmd,
		ctrlW:    ctrlW,
		statR:    statR,
		owner:    newGoOwner(),
		ctrlOpen: true,
	}
	s.owner.startSuccess()
	// Verify the supervisor is the leader of its own group; the supervisor
	// performs the equivalent check for the worker.
	if pgid, gerr := syscall.Getpgid(scmd.Process.Pid); gerr != nil || pgid != scmd.Process.Pid {
		s.closeCtrl()
		scmd.Process.Kill() // own unreaped direct child (G2): pre-start, no Wait in flight
		waitErr := s.waitSupervisor()
		ctrlW.Close()
		statR.Close()
		s.owner.finalize()
		return nil, errors.Join(errSupIPC, waitErr)
	}
	cfg, err := encodeSupConfig(&goSupConfig{
		Path: spec.Path,
		Argv: spec.Args,
		Env:  overrideChildRaceExitEnv(stripSupervisorRoleEnv(spec.Environ())),
		Dir:  spec.Dir,
	})
	if err != nil {
		s.closeCtrl()
		scmd.Process.Kill()
		waitErr := s.waitSupervisor()
		ctrlW.Close()
		statR.Close()
		s.owner.finalize()
		return nil, errors.Join(errSupIPC, waitErr)
	}
	if err := writeSupConfig(configW, cfg); err != nil {
		configW.Close()
		s.closeCtrl()
		scmd.Process.Kill()
		waitErr := s.waitSupervisor()
		ctrlW.Close()
		statR.Close()
		s.owner.finalize()
		return nil, errors.Join(errSupIPC, waitErr)
	}
	configW.Close() // config ends before the worker can start
	return s, nil
}

func writeSupConfig(f *os.File, data []byte) error {
	if err := f.SetWriteDeadline(time.Now().Add(goSupConfigDeadline)); err != nil {
		return err
	}
	for len(data) > 0 {
		n, err := f.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return errSupIPC
		}
	}
	return nil
}

func (s *supSpawn) closeCtrl() {
	if s.ctrlOpen {
		s.ctrlW.Close()
		s.ctrlOpen = false
	}
}

func (s *supSpawn) sendCtrl(f ctrlFrame, tolerateGone bool) error {
	if !s.ctrlOpen {
		return nil
	}
	s.ctrlSeq++
	f.S = s.ctrlSeq
	err := writeSupFrame(s.ctrlW, &f, goSupIdleDeadline)
	if err != nil {
		if tolerateGone && isPipeGone(err) {
			return nil
		}
		return err
	}
	return nil
}

func isPipeGone(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.ENXIO)
}

func isExitError(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

// run drives the protocol to completion and classifies the outcome with the
// same fatal/ordinary rules as the previous single-process implementation.
func (s *supSpawn) run(ctx context.Context, out, stderr *goProcessOutput) error {
	done := make(chan struct{})
	defer close(done)
	defer s.closeCtrl()
	defer closeGoPipe(s.statR)

	statCh := make(chan statEvent, 8)
	go func() {
		defer close(statCh)
		reader := newGoSupLineReader(s.statR, goSupIdleDeadline)
		for {
			line, rerr := reader.next()
			var ev statEvent
			if rerr != nil {
				ev.err = errSupIPC
			} else if line == nil {
				ev.eof = true // clean EOF; classified by the run loop
			} else {
				var f statFrame
				if derr := decodeSupFrame(line, &f); derr != nil {
					ev.err = derr
				} else if aerr := s.statSeq.accept(f.S); aerr != nil {
					observeStatFrame(f, aerr)
					ev.err = aerr
				} else {
					observeStatFrame(f, nil)
					ev.frame = f
				}
			}
			select {
			case statCh <- ev:
			case <-done:
				return
			}
			if ev.err != nil {
				return
			}
			if ev.eof {
				return
			}
		}
	}()

	awaitStat := func(timeout time.Duration) (statFrame, error) {
		select {
		case ev, ok := <-statCh:
			if !ok {
				return statFrame{}, errSupIPC
			}
			if ev.err != nil {
				return statFrame{}, ev.err
			}
			if ev.eof {
				// EOF during a phase wait: the supervisor is gone before
				// the phase completed.
				return statFrame{}, errSupIPC
			}
			return ev.frame, nil
		case <-time.After(timeout):
			return statFrame{}, errSupTimeout
		}
	}

	handshakeFail := func(perr error) error {
		s.closeCtrl()
		waitErr := s.waitSupervisor()
		s.finishOwner()
		return &goExecutionError{errors.Join(perr, waitErr)}
	}

	ready, err := awaitStat(goSupReadyDeadline)
	if err != nil || ready.T != statReady {
		perr := err
		if perr == nil {
			perr = errSupProtocol
		}
		if err == nil && ready.T == statFatal {
			perr = reconstructSupervisorCause(ready.Cause, ready.Errno)
		}
		return handshakeFail(perr)
	}
	if cerr := ctx.Err(); cerr != nil {
		s.sendCtrl(ctrlFrame{T: ctrlCancel}, false)
		return handshakeFail(cerr)
	}
	if serr := s.sendCtrl(ctrlFrame{T: ctrlStart}, false); serr != nil {
		return handshakeFail(serr)
	}
	ack, err := awaitStat(goSupStartAckDeadline)
	if err != nil {
		return handshakeFail(err)
	}
	switch ack.T {
	case statStarted:
		s.workerPid = ack.Pid // diagnostics only: never signalled by the parent
	case statStartFailed:
		perr := fmtStartFailed(ack.Errno)
		return handshakeFail(perr)
	case statFatal:
		return handshakeFail(reconstructSupervisorCause(ack.Cause, ack.Errno))
	default:
		return handshakeFail(errSupProtocol)
	}

	copied := make(chan error, 2)
	go func() { copied <- out.copy() }()
	go func() { copied <- stderr.copy() }()

	var failures error
	stopNeeded := false
	cancelSent := false
	sawExitObserved := false
	sawFatal := false
	ipcLost := false
	// statClosed becomes true when the stat stream reached a clean EOF (or
	// the channel closed after it). Once a COMPLETE was accepted in-loop,
	// the loop drains until then so trailing frames (duplicate COMPLETE,
	// FATAL after COMPLETE) are always classified, deterministically.
	statClosed := false
	completeSeen := false
	var complete statFrame
	remaining := 2
	contextDone := ctx.Done()
	var pipeDeadline <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	ensurePipeTimer := func() {
		if pipeDeadline == nil {
			timer = time.NewTimer(goWaitDelay)
			pipeDeadline = timer.C
		}
	}
	// Post-cancel bound (F03-IR-05): once cancellation demands supervisor
	// action, the wait for EXIT_OBSERVED/COMPLETE is bounded by the same
	// deadline the FINALIZE phase uses; an unresponsive supervisor then
	// becomes an IPC loss handled by the sequential guard instead of
	// waiting out the full idle budget.
	var cancelBound <-chan time.Time
	var cancelTimer *time.Timer
	defer func() {
		if cancelTimer != nil {
			cancelTimer.Stop()
		}
	}()
	armCancelBound := func() {
		if cancelBound == nil {
			cancelTimer = time.NewTimer(goSupCompleteDeadline)
			cancelBound = cancelTimer.C
		}
	}
	abortIPC := func() {
		if !ipcLost {
			ipcLost = true
			failures = errors.Join(failures, errSupIPC)
			s.owner.ipcLost(errSupIPC)
			ensurePipeTimer()
			s.closeCtrl() // abort: a responsive supervisor stops and collects
		}
	}
	sendCancel := func() {
		if cancelSent {
			return
		}
		cancelSent = true
		if serr := s.sendCtrl(ctrlFrame{T: ctrlCancel}, true); serr != nil {
			abortIPC()
		}
	}
	// drainStat consumes the stat stream to its end after a valid COMPLETE
	// was accepted post-FINALIZE. The reader goroutine delivers every
	// pre-EOF frame before the EOF itself, so draining to the stream end
	// classifies trailing frames (duplicate COMPLETE, FATAL after COMPLETE)
	// deterministically instead of racing the loop exit. A conforming
	// supervisor exits right after COMPLETE, making the drain immediate; a
	// stalled one is bounded by the phase deadline, and the sequential
	// wait guard bounds the rest.
	drainStat := func() {
		if statCh == nil {
			return
		}
		deadline := time.After(goSupCompleteDeadline)
		for {
			select {
			case ev, ok := <-statCh:
				if !ok || ev.eof {
					statCh = nil
					statClosed = true
					return
				}
				if ev.err != nil {
					statCh = nil
					abortIPC()
					return
				}
				switch ev.frame.T {
				case statComplete:
					if aerr := completeAnomaly(ev.frame); aerr != nil {
						failures = errors.Join(failures, aerr)
					} else {
						failures = errors.Join(failures, fmt.Errorf("%w: duplicate complete", errSupProtocol))
					}
				case statFatal:
					failures = errors.Join(failures, reconstructSupervisorCause(ev.frame.Cause, ev.frame.Errno))
				default:
					failures = errors.Join(failures, errSupProtocol)
				}
			case <-deadline:
				return
			}
		}
	}

	for {
		if (sawExitObserved || sawFatal || ipcLost) && remaining == 0 && (ipcLost || statClosed || !completeSeen) {
			break
		}
		select {
		case ev, ok := <-statCh:
			if !ok {
				// Channel closed after EOF/error was consumed: no further
				// frames can ever arrive on this stream.
				statCh = nil
				statClosed = true
				continue
			}
			if ev.eof {
				// Clean EOF. After a terminal exchange (COMPLETE or FATAL)
				// this is the benign end of the stream — a conforming
				// supervisor exits right after its last frame. EOF before
				// any terminal exchange means the supervisor died
				// mid-protocol: IPC loss.
				statCh = nil
				statClosed = true
				if !completeSeen && !sawFatal && !ipcLost {
					abortIPC()
				}
				continue
			}
			if ev.err != nil {
				statCh = nil
				abortIPC()
				continue
			}
			switch ev.frame.T {
			case statExitObserved:
				sawExitObserved = true
				s.owner.exitObserved()
				ensurePipeTimer()
			case statFatal:
				sawFatal = true
				failures = errors.Join(failures, reconstructSupervisorCause(ev.frame.Cause, ev.frame.Errno))
				ensurePipeTimer()
			case statComplete:
				ensurePipeTimer()
				if completeSeen {
					// A conforming supervisor sends exactly one COMPLETE.
					sawFatal = true
					failures = errors.Join(failures, fmt.Errorf("%w: duplicate complete", errSupProtocol))
					continue
				}
				completeSeen = true
				complete = ev.frame
				if aerr := completeAnomaly(ev.frame); aerr != nil {
					// F03-IR-04: an anomalous COMPLETE is fatal on its own,
					// whether or not a FATAL frame preceded it.
					sawFatal = true
					failures = errors.Join(failures, aerr)
				}
			default:
				sawFatal = true
				failures = errors.Join(failures, errSupProtocol)
				ensurePipeTimer()
			}
		case copyErr := <-copied:
			remaining--
			failures = errors.Join(failures, copyErr)
			if copyErr != nil && !sawExitObserved && !sawFatal && !ipcLost {
				stopNeeded = true
				sendCancel()
				armCancelBound()
			}
		case <-contextDone:
			contextDone = nil
			stopNeeded = true
			failures = errors.Join(failures, ctx.Err())
			s.owner.cancel(ctx.Err())
			sendCancel()
			armCancelBound()
		case <-cancelBound:
			cancelBound = nil
			// F03-IR-05: the supervisor did not progress to
			// EXIT_OBSERVED/COMPLETE within the post-cancel bound; declare
			// IPC loss and finish through the sequential guard.
			abortIPC()
		case <-pipeDeadline:
			pipeDeadline = nil
			failures = errors.Join(failures, exec.ErrWaitDelay, closeGoPipe(out.reader), closeGoPipe(stderr.reader))
		}
	}

	if !completeSeen && !ipcLost && !statClosed {
		// FINALIZE is the irreversible cutoff: latch the stop decision now.
		// (statClosed skips the phase: the supervisor is already gone, and
		// those shapes classify as fatal below.)
		stop := stopNeeded || ctx.Err() != nil
		if serr := s.sendCtrl(ctrlFrame{T: ctrlFinalize, Stop: stop}, true); serr != nil {
			failures = errors.Join(failures, serr)
		}
		f, aerr := awaitStat(goSupCompleteDeadline)
		if aerr != nil {
			failures = errors.Join(failures, aerr)
		} else if f.T == statComplete {
			if aerr := completeAnomaly(f); aerr != nil {
				// F03-IR-04: post-FINALIZE COMPLETE frames are validated
				// identically.
				failures = errors.Join(failures, aerr)
			}
			completeSeen = true
			complete = f
			if failures == nil {
				// A valid COMPLETE, but trailing frames may still be in
				// flight; drain for deterministic classification.
				drainStat()
			}
		} else if f.T == statFatal {
			failures = errors.Join(failures, reconstructSupervisorCause(f.Cause, f.Errno))
		} else {
			failures = errors.Join(failures, errSupProtocol)
		}
	}

	s.closeCtrl()
	waitErr := s.waitSupervisor()
	s.finishOwner()

	failures = errors.Join(failures, ctx.Err())
	if failures != nil {
		return &goExecutionError{errors.Join(failures, waitErr)}
	}
	if completeSeen && complete.Reaped {
		if merr := validateSupMirror(waitErr, complete); merr != nil {
			return &goExecutionError{errors.Join(merr, waitErr)}
		}
		return waitErr // nil or the ordinary *exec.ExitError of the supervisor mirror
	}
	return &goExecutionError{errors.Join(errSupProtocol, waitErr)}
}

func (s *supSpawn) finishOwner() {
	s.owner.finalize()
}

// supWaitIdentity returns the wait-authorization evidence for the parent's
// single wait on the supervisor. Each literal is argued, not guessed
// (F03-IR-03):
//   - DirectChild: s.cmd is an exec.Cmd child this process started and the
//     observed pid is cmd.Process.Pid.
//   - SoleOwner: supSequentialWait runs the only Wait on this goroutine;
//     no other wait for this child exists anywhere.
//   - OSWaitRight: at admission time no consuming Wait has run, so the
//     kernel wait right over the unreaped child is intact.
//   - NotAlreadyReap: same — admission strictly precedes the first Wait.
//   - ReuseSafe: the child is unreaped at admission, so its PID is still
//     reserved by the live child or its zombie.
//   - CmdConsistent: exec.Cmd's internal Wait has not started; this call is
//     the first and only one.
func (s *supSpawn) supWaitIdentity() goOwnerIdentity {
	return goOwnerIdentity{
		DirectChild:    true,
		SoleOwner:      true,
		OSWaitRight:    true,
		NotAlreadyReap: true,
		ReuseSafe:      true,
		CmdConsistent:  true,
	}
}

// supWaitObserve is the observation seam used by the sequential supervisor
// wait. Production always uses pollGoExit (waitid WNOWAIT); tests may
// replace it to force specific observation outcomes (F03-IR-01 regression
// coverage).
var supWaitObserve = pollGoExit

// supVerifyDisposition is the parent-side SIGCHLD disposition seam checked
// immediately before the guard kill (RR-A / F03-RR-07). Guard-kill legality
// rests on the supervisor's PID still being reserved by the unreaped child
// or its zombie; that reservation holds only while this process's SIGCHLD
// disposition reserves exited children (handler-based, no SA_NOCLDWAIT). If
// something changed it to SIG_IGN/SA_NOCLDWAIT after startup, the child may
// already be auto-reaped and the PID reusable, so signaling is refused.
// Production always uses verifyGoChildDisposition; tests may stub it.
var supVerifyDisposition = verifyGoChildDisposition

// testHookWaitEvents, when non-nil, receives the ordered decision events of
// the sequential supervisor wait ("poll:pending", "poll:terminal",
// "poll:echild", "poll:error", "kill", "wait"). It is nil in production and
// set only by tests.
var testHookWaitEvents func(event string)

func waitTrace(event string) {
	if testHookWaitEvents != nil {
		testHookWaitEvents(event)
	}
}

// waitSupervisor performs the parent's single wait for its direct child,
// admitting it through the owner gate before the wait it gates (F03-IR-03).
func (s *supSpawn) waitSupervisor() error {
	if err := s.owner.beginWait(s.supWaitIdentity()); err != nil {
		// Admission refused: never issue an unsafe wait. A leaked child is
		// the documented cost of blocked admission (same trade-off as the
		// supervisor side); the caller classifies the outcome as fatal.
		return err
	}
	waitErr := s.supSequentialWait()
	s.owner.waitReturned(waitErr == nil || isExitError(waitErr), waitErr)
	return waitErr
}

// supSequentialWait reaps the supervisor exactly once with the signal
// cutoff strictly before the consuming wait (Decision 1; F03-IR-01 fix).
// The previous implementation ran Wait on a helper goroutine and could call
// Kill from the caller goroutine after that Wait had already reaped the
// child — on Darwin (no pidfd, blockUntilWaitable stub) the numeric kill
// could then target a reused PID. Everything now runs sequentially on this
// one goroutine, using the same technique the supervisor uses for the
// worker:
//
//  1. Non-reaping observation: poll the supervisor with waitid
//     (P_PID, WEXITED|WNOWAIT|WNOHANG) in goSupPollSlice steps for up to
//     goSupWaitGuard. WNOWAIT never collects, so the supervisor's PID
//     stays reserved — live child or zombie — for the whole decision
//     window, and a terminal si_code (CLD_EXITED/KILLED/DUMPED) is
//     distinguished from stopped/continued events.
//  2. Terminal observation: the supervisor is an unreaped zombie. The Wait
//     reaps it; no signal is ever issued.
//  3. Guard expiry without a terminal observation: the parent's own
//     SIGCHLD disposition is verified to still reserve exited children
//     (RR-A / F03-RR-07; fail-closed — no signal on doubt), then Kill.
//     This is legal ownership-based termination of the parent's own
//     unreaped child (G2): the only Wait on s.cmd is this goroutine's and
//     has not started, and the unreaped child or its zombie still
//     reserves the PID, so the signal can never reach a reused PID. Then
//     Wait, strictly after the signal cutoff.
//  4. ECHILD from the observation: the child was collected outside this
//     Process; signal authority is lost, so no signal is issued and the
//     Wait surfaces the outcome for the caller's fatal classification.
//
// The guard bounds the kill decision, not the OS's delivery of an
// already-signaled death: after the Kill of a direct child, the Wait below
// blocks only on the kernel making that death observable (as before).
// The single Wait call site and the at-most-once Kill before it are pinned
// statically by TestSupWaitSequentialStatic.
func (s *supSpawn) supSequentialWait() error {
	pid := s.cmd.Process.Pid
	deadline := time.Now().Add(goSupWaitGuard)
	observed := ""
	for observed == "" {
		terminal, perr := supWaitObserve(pid)
		switch {
		case perr == nil && terminal:
			waitTrace("poll:terminal")
			observed = "terminal"
		case perr != nil && errors.Is(perr, syscall.ECHILD):
			waitTrace("poll:echild")
			observed = "echild"
		case perr != nil:
			waitTrace("poll:error")
			// Observation failed without reporting ownership loss (only
			// ECHILD means that); ownership and signal authority hold, so
			// keep polling until the guard expires, then kill before the
			// single wait below.
		default:
			waitTrace("poll:pending")
		}
		if observed != "" {
			break
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(goSupPollSlice)
	}
	if observed == "" {
		// RR-A / F03-RR-07: the guard kill's PID-reservation precondition
		// is verified at decision time instead of assumed. If this
		// process's SIGCHLD disposition can no longer reserve exited
		// children, the supervisor may already be auto-reaped and its PID
		// released for reuse, so no signal is issued at all; the caller
		// classifies fatally (the child is left unwaited — the documented
		// cost of refusing an unsafe signal, the same trade-off waitSupervisor
		// accepts when wait admission is refused).
		if verr := supVerifyDisposition(); verr != nil {
			waitTrace("guard:refuse")
			return fmt.Errorf("%w: guard kill refused: %w", errSupProtocol, verr)
		}
		waitTrace("kill")
		if kerr := s.cmd.Process.Kill(); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
			_ = kerr // the Wait below reports the definitive outcome
		}
	}
	waitTrace("wait")
	return s.cmd.Wait()
}

// completeAnomaly returns the failure a COMPLETE frame carries (F03-IR-04).
// A conforming supervisor delivers anomalies as a FATAL frame first and then
// only ever sends COMPLETE frames with reaped=true and collected exit or
// signal facts; the parent must not depend on that ordering, so every
// anomaly is fatal on its own. Reaped+Echild is contradictory by
// construction (ECHILD means the child was collected elsewhere).
func completeAnomaly(f statFrame) error {
	if f.Echild && f.Reaped {
		return fmt.Errorf("%w: contradictory echild and reaped", errSupProtocol)
	}
	if f.Cause != "" {
		return reconstructSupervisorCause(f.Cause, f.Errno)
	}
	if f.Echild {
		return fmt.Errorf("%w: echild without cause", errSupProtocol)
	}
	if !f.Reaped {
		return fmt.Errorf("%w: worker not collected", errSupProtocol)
	}
	return nil
}

// validateSupMirror enforces that the supervisor's own exit status mirrors
// the COMPLETE frame it reported for the collected worker.
func validateSupMirror(waitErr error, c statFrame) error {
	var exitErr *exec.ExitError
	if c.Reaped && c.Signaled {
		if !errors.As(waitErr, &exitErr) {
			return errSupMirrorMismatch
		}
		ws, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok || !ws.Signaled() || ws.Signal() != syscall.Signal(c.Signal) {
			return errSupMirrorMismatch
		}
		return nil
	}
	if c.Reaped && c.Exited {
		if c.Code == 0 {
			if waitErr != nil {
				return errSupMirrorMismatch
			}
			return nil
		}
		if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != c.Code {
			return errSupMirrorMismatch
		}
		return nil
	}
	return errSupMirrorMismatch
}

func fmtStartFailed(errno int) error {
	return &goExecutionError{startFailedError(syscall.Errno(errno))}
}

type startFailedError syscall.Errno

func (e startFailedError) Error() string {
	return "start worker: " + syscall.Errno(e).Error()
}

func (e startFailedError) Is(target error) bool {
	return syscall.Errno(e) == target
}
