//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"
)

// The private supervisor owns the Go worker process exclusively: it is the
// sole waiter and the sole signal authority for the worker, and it mirrors
// the worker's terminal status to the parent over the stat pipe before
// exiting itself. It never reaps via raw wait4; terminal detection uses
// non-reaping WNOWAIT polls only.

const goSupPollSlice = 10 * time.Millisecond

// supFaultEnv, when set in the supervisor's environment, forces the worker
// exit observation used by serveLoop to fail in a controlled way. It exists
// so tests can exercise the ECHILD and observer-error branches at runtime
// (F03-IR-03 / RR-8); exit-before-verify parks the supervisor after the
// worker start until the worker has exited (sequence diagnostics).
// Production supervisors are spawned with the exact
// three-entry environment built by supervisorRoleEnv, which never carries
// this variable, so the fault injection is unreachable in production by
// construction.
const supFaultEnv = "SR_F03_TEST_FAULT"

// RunSupervisorRole runs the private supervisor role in the current process.
// It returns the process exit code. Invalid role activation fails closed
// (125) and never falls through to the CLI.
func RunSupervisorRole() int {
	if !HasSupervisorRole() || !validSupervisorNonce(os.Getenv(goSupervisorNonceEnv)) {
		return 125
	}
	// Validate the activation surface BEFORE flipping O_NONBLOCK or reading
	// anything: fds 0, 1, and 3 must be actual pipes (F03-IR-11). A non-pipe
	// fd would otherwise be flipped to non-blocking and parsed as a protocol
	// stream, failing later and less diagnosably. A mis-activation reports
	// the reason on stderr instead of exiting silently.
	if err := verifySupActivationPipes(); err != nil {
		fmt.Fprintf(os.Stderr, "stateripple: refusing supervisor role activation: %v\n", err)
		return 125
	}
	return runSupervisor(newSupPipeFile(0, "sr-ctrl"), newSupPipeFile(1, "sr-stat"))
}

// verifySupActivationPipes asserts that the descriptors the supervisor
// protocol depends on (ctrl=0, stat=1, config=3) are FIFOs. Regular files,
// terminals, sockets, or closed descriptors indicate the role was activated
// outside the private spawn path, and are rejected before any I/O. The
// wrapped syscall.Fstat is used deliberately: on darwin the raw SYS_FSTAT
// fills the kernel's struct stat layout, which differs from the libc
// layout syscall.Stat_t describes.
func verifySupActivationPipes() error {
	for _, fd := range []int{0, 1, 3} {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return fmt.Errorf("descriptor %d unusable: %v", fd, err)
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
			return fmt.Errorf("descriptor %d is not a pipe (mode %#o)", fd, st.Mode&syscall.S_IFMT)
		}
	}
	return nil
}

// newSupPipeFile wraps an inherited protocol pipe descriptor as an *os.File
// with working read/write deadlines. os.NewFile registers a passed-in
// descriptor with the runtime poller only when it is already non-blocking,
// and every deadline API fails otherwise. Flipping O_NONBLOCK here is safe:
// the flag belongs to this open file description alone (the parent keeps the
// other pipe end), and the supervisor is single-threaded at call time.
// Worker data descriptors (fds 4, 5) must NOT go through this helper: they
// are dup'd into the worker, and a non-blocking flag would leak into the
// worker's raw writes.
func newSupPipeFile(fd int, name string) *os.File {
	_ = syscall.SetNonblock(fd, true)
	return os.NewFile(uintptr(fd), name)
}

type supSession struct {
	ctrl           *os.File
	stat           *os.File
	ctrlBuf        []byte
	ctrlEOF        bool
	ctrlSeq        goSupSeq
	statSeq        int
	owner          *goOwner
	wcmd           *exec.Cmd
	workerPid      int
	startedAt      time.Time // worker Start() returned; diagnostics only
	phase          string    // diagnostics only: pre-ready | start | verify | serve
	fatalDetail    string    // diagnostics only: bounded context of the FATAL frame
	stopped        bool
	terminalSeen   bool
	cancelReceived bool
}

var goSupWorkers atomic.Int64 // workers spawned by this supervisor (diagnostics)

func runSupervisor(ctrl, stat *os.File) int {
	if err := verifySupDescriptors(); err != nil {
		return supervisorFatal(stat, goCauseInternal, 0)
	}
	if err := verifyGoChildDisposition(); err != nil {
		return supervisorFatal(stat, goCauseInternal, 0)
	}
	cfgR := newSupPipeFile(3, "sr-config")
	outW := os.NewFile(4, "sr-worker-stdout")
	errW := os.NewFile(5, "sr-worker-stderr")
	cfg, err := readSupConfig(cfgR)
	cfgR.Close()
	if err != nil {
		outW.Close()
		errW.Close()
		return supervisorFatal(stat, goCauseProtocol, 0)
	}
	s := &supSession{ctrl: ctrl, stat: stat, owner: newGoOwner(), phase: "start"}
	defer stat.Close()
	if err := s.sendStat(statFrame{T: statReady}); err != nil {
		outW.Close()
		errW.Close()
		return 126
	}
	// Pre-start control: START, CANCEL (abort), or ctrl EOF (parent gone).
	frame, eof, err := s.awaitCtrl(goSupCtrlStartDeadline)
	if err != nil {
		outW.Close()
		errW.Close()
		s.fatalDetail = "await-start: " + err.Error()
		return s.fatalExit(goCauseProtocol, 0)
	}
	if eof {
		outW.Close()
		errW.Close()
		return 0 // nothing owned; clean abort
	}
	if aerr := s.ctrlSeq.accept(frame.S); aerr != nil {
		outW.Close()
		errW.Close()
		s.fatalDetail = "start-sequence: " + aerr.Error()
		return s.fatalExit(goCauseProtocol, 0)
	}
	if frame.T == ctrlCancel {
		outW.Close()
		errW.Close()
		return 0
	}
	if frame.T != ctrlStart {
		outW.Close()
		errW.Close()
		s.fatalDetail = "start-frame-type: " + frame.T
		return s.fatalExit(goCauseProtocol, 0)
	}
	// Spawn the worker in its own verified process group. The command is
	// deliberately context-less: the Go runtime kill/ErrWaitDelay path can
	// never engage (S5).
	wcmd := &exec.Cmd{
		Path:        cfg.Path,
		Args:        cfg.Argv,
		Env:         cfg.Env,
		Dir:         cfg.Dir,
		Stdin:       nil,
		Stdout:      outW,
		Stderr:      errW,
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
		WaitDelay:   goWaitDelay,
	}
	// Mark the worker-data write ends close-on-exec (F03-IR-10). The worker
	// receives dup'd copies at fds 1 and 2 (dup2 clears the flag on the
	// copies); the supervisor's originals at 4 and 5 then close in the worker
	// at execve. Without this, a worker that spawns its own children would
	// leak the pipe write-ends into them and the parent's readers would not
	// see EOF until every grandchild exits.
	syscall.CloseOnExec(4)
	syscall.CloseOnExec(5)
	if err := wcmd.Start(); err != nil {
		outW.Close()
		errW.Close()
		s.owner.startFailure(err)
		errno := errnoOf(err)
		s.sendStat(statFrame{T: statStartFailed, Errno: int(errno)})
		return 126
	}
	s.owner.startSuccess()
	s.wcmd = wcmd
	s.workerPid = wcmd.Process.Pid
	goSupWorkers.Add(1)
	s.startedAt = time.Now()
	s.phase = "verify"
	// Test-only parking (SR_F03_TEST_FAULT=exit-before-verify) so the
	// verification below can be exercised against an exited-but-unreaped
	// worker. Production spawns never carry the fault environment.
	if os.Getenv(supFaultEnv) == "exit-before-verify" {
		supTestParkedUntilWorkerExit(s.workerPid)
	}
	if pgid, gerr := syscall.Getpgid(s.workerPid); gerr != nil || pgid != s.workerPid {
		// Group verification failed: stop what we own, wait once, fail.
		errno := 0
		if gerr != nil {
			errno = int(errnoOf(gerr))
		}
		s.fatalDetail = fmt.Sprintf("group-verify: pgid=%d want=%d pgid_errno=%d start_to_verify=%s",
			pgid, s.workerPid, errno, time.Since(s.startedAt).Round(time.Microsecond))
		s.groupStop()
		s.soleWaitAndReport()
		return s.fatalExit(goCauseInternal, errno)
	}
	outW.Close()
	errW.Close()
	if err := s.sendStat(statFrame{T: statStarted, Pid: s.workerPid}); err != nil {
		s.groupStop()
		s.soleWaitAndReport()
		return 125
	}
	return s.serveLoop()
}

// serveLoop polls the worker for terminal state while serving control frames.
func (s *supSession) serveLoop() int {
	s.phase = "serve"
	for {
		line, eof, err := s.ctrlWait(goSupPollSlice)
		if err != nil {
			s.fatalStat(goCauseIPC, 0)
			return s.stopWaitExit(goCauseIPC)
		}
		if eof {
			// Parent is gone: stop the owned group if still authorized and
			// collect the worker; no COMPLETE can be delivered.
			s.owner.ipcLost(errSupIPC)
			return s.stopWaitExit(goCauseIPC)
		}
		if line != nil {
			var frame ctrlFrame
			if derr := decodeSupFrame(line, &frame); derr != nil {
				s.fatalStat(goCauseProtocol, 0)
				return s.stopWaitExit(goCauseProtocol)
			}
			if aerr := s.ctrlSeq.accept(frame.S); aerr != nil {
				s.fatalStat(goCauseProtocol, 0)
				return s.stopWaitExit(goCauseProtocol)
			}
			switch frame.T {
			case ctrlCancel:
				s.cancelReceived = true
				s.groupStop()
			case ctrlFinalize:
				if frame.Stop || s.cancelReceived {
					s.groupStop()
				}
				return s.finalize()
			default:
				s.fatalStat(goCauseProtocol, 0)
				return s.stopWaitExit(goCauseProtocol)
			}
			continue
		}
		// Poll tick: non-reaping terminal observation of the worker. The
		// observation seam exists so tests can force the ECHILD and
		// observer-error branches at runtime (F03-IR-03/RR-8); the fault
		// env is unreachable in production spawns by construction.
		if s.terminalSeen {
			continue
		}
		terminal, perr := supObserveWorkerExit(s.workerPid)
		if perr != nil {
			if errors.Is(perr, syscall.ECHILD) {
				return s.handleECHILD()
			}
			return s.handleObserverError(perr)
		}
		if terminal && s.owner.exitObserved() {
			s.terminalSeen = true
			if serr := s.sendStat(statFrame{T: statExitObserved}); serr != nil {
				s.groupStop()
				return s.finalize()
			}
		}
	}
}

// supObserveWorkerExit is the worker exit-observation seam. It normally
// delegates to the non-reaping pollGoExit; when the test-fault environment
// is set (possible only under a test harness that spawns the supervisor
// directly — production spawns carry exactly the supervisorRoleEnv entries)
// it reports a forced observation failure so the ECHILD and observer paths
// are exercised end to end.
func supObserveWorkerExit(pid int) (bool, error) {
	switch os.Getenv(supFaultEnv) {
	case "observe-echild":
		return false, syscall.ECHILD
	case "observe-error":
		return false, syscall.EIO
	default:
		return pollGoExit(pid)
	}
}

// handleECHILD covers ownership loss detected by the poll: someone else
// collected the worker. Signal authority is revoked irreversibly; the sole
// hygiene wait (ECHILD return) closes the Go bookkeeping; COMPLETE records
// the loss without claiming a reap.
func (s *supSession) handleECHILD() int {
	s.owner.loseOwnership(syscall.ECHILD)
	s.fatalStat(goCauseECHILD, int(syscall.ECHILD))
	waitErr := s.soleWaitAndReport()
	if waitErr == nil || !errors.Is(waitErr, syscall.ECHILD) {
		// The hygiene wait did not return ECHILD as expected; treat as
		// internal inconsistency but never claim a reap.
		s.completeStat(statFrame{T: statComplete, Cause: goCauseECHILD, Echild: true, Reaped: false})
		return 125
	}
	s.completeStat(statFrame{T: statComplete, Cause: goCauseECHILD, Echild: true, Reaped: false})
	return 125
}

// handleObserverError covers non-ECHILD observation failures. Ownership is
// retained, so the owned group is stopped while signal authority holds, and
// the worker is collected by the sole wait.
func (s *supSession) handleObserverError(perr error) int {
	errno := errnoOf(perr)
	s.groupStop()
	s.fatalStat(goCauseObserver, int(errno))
	waitErr := s.soleWaitAndReport()
	f := statFrame{T: statComplete, Cause: goCauseObserver, Errno: int(errno)}
	if waitErr != nil && errors.Is(waitErr, syscall.ECHILD) {
		f.Echild = true
		f.Reaped = false
		f.Cause = goCauseECHILD
		s.completeStat(f)
		return 125
	}
	s.completeWaitStatus(&f)
	return s.mirrorExit(f)
}

// finalize performs the embedded stop (already applied by the caller when
// requested), the single wait, and the mirror exit.
func (s *supSession) finalize() int {
	f := statFrame{T: statComplete}
	waitErr := s.soleWaitAndReport()
	if waitErr != nil && errors.Is(waitErr, syscall.ECHILD) {
		f.Echild = true
		f.Reaped = false
		f.Cause = goCauseECHILD
		s.completeStat(f)
		return 125
	}
	s.completeWaitStatus(&f)
	return s.mirrorExit(f)
}

// stopWaitExit is the parent-loss path: stop the owned group (if still
// authorized), collect the worker, and exit without delivering COMPLETE.
func (s *supSession) stopWaitExit(cause string) int {
	s.groupStop()
	s.owner.ipcLost(errSupIPC)
	s.soleWaitAndReport()
	return 125
}

// soleWaitAndReport performs the single admitted Cmd.Wait for the worker.
func (s *supSession) soleWaitAndReport() error {
	id := goOwnerIdentity{
		DirectChild:    true,
		SoleOwner:      true,
		OSWaitRight:    true,
		NotAlreadyReap: true,
		ReuseSafe:      true,
		CmdConsistent:  true,
	}
	if err := s.owner.beginWait(id); err != nil {
		// Blocked-unsafe or duplicate: never issue an unsafe wait.
		return err
	}
	waitErr := s.wcmd.Wait()
	if waitErr != nil && errors.Is(waitErr, syscall.ECHILD) {
		s.owner.waitReturned(false, waitErr)
	} else {
		s.owner.waitReturned(true, nil)
	}
	return waitErr
}

// completeWaitStatus fills f from the collected worker's ProcessState.
// f must be a pointer: the caller reuses the filled frame in mirrorExit.
func (s *supSession) completeWaitStatus(f *statFrame) {
	ps := s.wcmd.ProcessState
	if ps == nil || ps.Pid() != s.workerPid {
		f.Reaped = false
		s.completeStat(*f)
		return
	}
	f.Reaped = true
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if !ok {
		f.Reaped = false
		s.completeStat(*f)
		return
	}
	if ws.Exited() {
		f.Exited = true
		f.Code = ws.ExitStatus()
	}
	if ws.Signaled() {
		f.Signaled = true
		f.Signal = int(ws.Signal())
	}
	s.completeStat(*f)
}

// mirrorExit exits the supervisor so that its own terminal status mirrors the
// collected worker status reported in COMPLETE.
func (s *supSession) mirrorExit(f statFrame) int {
	s.owner.finalize()
	if f.Reaped && f.Exited {
		if f.Code >= 0 && f.Code < 256 {
			os.Exit(f.Code)
		}
		return 125
	}
	if f.Reaped && f.Signaled {
		sig := syscall.Signal(f.Signal)
		if sig > 0 && sig != syscall.SIGKILL && sig != syscall.SIGSTOP {
			// Suppress the supervisor's own core dump (F03-RR-03): the
			// self-kill below is a real core-action death, so with
			// RLIMIT_CORE > 0 the kernel would drop a `core` file into
			// the supervisor's working directory — the CLI's cwd, i.e.
			// the analyzed repository — leaking the worker argv/env
			// transferred over the config pipe. Cur=0 disables dumping
			// without changing the death's signal classification (the
			// parent compares only the signal number), and the worker's
			// own crash artifacts are untouched. Best effort, like the
			// disposition reset below.
			var rl syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &rl); err == nil {
				rl.Cur = 0
				_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &rl)
			}
			// The Go runtime installs handlers for most fatal signals
			// (ABRT, SEGV, BUS, PIPE, ...); killing self under a handler
			// lets the runtime "recover" into a Go-coded exit instead of
			// dying by the signal, which would break the exit-status
			// mirror. Reset the disposition to SIG_DFL and unblock the
			// signal first so the kill is delivered natively (F03-IR-06).
			// The reset failure path still kills: the mirror is best
			// effort, and the parent classifies from the COMPLETE frame.
			_ = resetSignalDefault(sig)
			syscall.Kill(os.Getpid(), sig)
			time.Sleep(100 * time.Millisecond)
		} else if sig == syscall.SIGKILL {
			// SIGKILL to self is permitted on both platforms.
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			time.Sleep(100 * time.Millisecond)
		}
		return 125
	}
	return 125
}

// groupStop issues the single owned-group stop while signal authority holds.
func (s *supSession) groupStop() {
	if s.stopped {
		return
	}
	if err := s.owner.signalAllowed(); err != nil {
		return // revoked: never signal after ownership loss
	}
	if s.wcmd == nil || s.wcmd.Process == nil {
		return
	}
	kerr := syscall.Kill(-s.workerPid, syscall.SIGKILL)
	if kerr != nil && !errors.Is(kerr, syscall.ESRCH) {
		// Group may already be gone; ESRCH is tolerated.
		_ = kerr
	}
	s.stopped = true
}

// ctrlWait waits up to d for a complete control line. It returns the line
// (without newline), or eof when the parent closed ctrl, or err for
// non-retryable read failures. A nil result with nil error is a poll tick.
func (s *supSession) ctrlWait(d time.Duration) (line []byte, eof bool, err error) {
	if i := indexByte(s.ctrlBuf, '\n'); i >= 0 {
		line = s.ctrlBuf[:i]
		s.ctrlBuf = s.ctrlBuf[i+1:]
		return line, false, nil
	}
	if len(s.ctrlBuf) > goSupFrameMax {
		return nil, false, errSupProtocol
	}
	if s.ctrlEOF {
		return nil, true, nil
	}
	if derr := s.ctrl.SetReadDeadline(time.Now().Add(d)); derr != nil {
		return nil, false, derr
	}
	var tmp [512]byte
	n, rerr := s.ctrl.Read(tmp[:])
	if n > 0 {
		s.ctrlBuf = append(s.ctrlBuf, tmp[:n]...)
	}
	if rerr != nil {
		if errors.Is(rerr, os.ErrDeadlineExceeded) || errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EINTR) {
			return nil, false, nil // tick
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, syscall.EPIPE) {
			s.ctrlEOF = true
			return nil, true, nil
		}
		return nil, false, rerr
	}
	return nil, false, nil
}

// awaitCtrl blocks (in poll slices) until a full control frame arrives, the
// deadline elapses, or ctrl reaches EOF.
func (s *supSession) awaitCtrl(timeout time.Duration) (frame ctrlFrame, eof bool, err error) {
	deadline := time.Now().Add(timeout)
	for {
		line, gotEOF, rerr := s.ctrlWait(goSupPollSlice)
		if rerr != nil {
			return frame, false, rerr
		}
		if gotEOF {
			return frame, true, nil
		}
		if line != nil {
			if derr := decodeSupFrame(line, &frame); derr != nil {
				return frame, false, derr
			}
			return frame, false, nil
		}
		if time.Now().After(deadline) {
			return frame, false, errSupTimeout
		}
	}
}

func (s *supSession) sendStat(f statFrame) error {
	s.statSeq++
	f.S = s.statSeq
	if err := writeSupFrame(s.stat, &f, goSupIdleDeadline); err != nil {
		return err
	}
	return nil
}

func (s *supSession) fatalStat(cause string, errno int) {
	// The FATAL frame goes out first: it is the fail-closed signal the
	// parent waits for. The diagnostic line after it is best-effort and goes
	// to the supervisor's stderr only (the parent discards it in normal builds
	// and inherits it under the race detector). It carries the status
	// sequence, the cause, the errno and the worker state: never arguments,
	// environment values or the nonce. The phase, the exit class recorded
	// by the worker's single Wait and a bounded detail string (control
	// read error, frame type, group-verification result) are diagnostic
	// only; the detail never carries configuration, arguments or env.
	seq := s.statSeq + 1
	sendFailed := s.sendStat(statFrame{T: statFatal, Cause: cause, Errno: errno}) != nil
	age := "n/a"
	if !s.startedAt.IsZero() {
		age = time.Since(s.startedAt).Round(time.Microsecond).String()
	}
	// Before READY no owner exists yet; the ledger is reported as zero.
	var waits, returns int
	var reaped bool
	if s.owner != nil {
		st := s.owner.snapshot()
		waits, returns, reaped = st.WaitReqs, st.Returns, st.Reaped
	}
	exitClass := "n/a"
	if s.wcmd != nil && s.wcmd.ProcessState != nil {
		exitClass = supExitClass(s.wcmd.ProcessState)
	}
	_, _ = fmt.Fprintf(os.Stderr, "stateripple: supervisor fatal: seq=%d cause=%s errno=%d worker_started=%t wait_requests=%d wait_returns=%d reaped=%t worker_age=%s stat_write_failed=%t phase=%s worker_exit=%s detail=%s\n",
		seq, cause, errno, s.wcmd != nil, waits, returns, reaped, age, sendFailed,
		s.phase, exitClass, supDiagText(s.fatalDetail))
}

func (s *supSession) completeStat(f statFrame) {
	_ = s.sendStat(f)
}

// fatalExit reports a fatal condition on the session's status stream and
// returns the fatal exit code. From READY on, every FATAL frame
// continues the session sequence (READY is 1, so the first FATAL after
// it is 2). The parent validates the sequence and would otherwise
// reject the frame as a protocol violation ahead of the fatal cause.
func (s *supSession) fatalExit(cause string, errno int) int {
	s.fatalStat(cause, errno)
	return 126
}

// supervisorFatal reports a fatal condition before any session exists: it
// writes the first frame on the status pipe (sequence 1). It is valid for
// pre-READY failures only; after READY the status sequence belongs to the
// session and a fatal exit must go through (*supSession).fatalExit.
func supervisorFatal(stat *os.File, cause string, errno int) int {
	s := &supSession{stat: stat, phase: "pre-ready"}
	s.fatalStat(cause, errno)
	return 126
}

// supTestParkedUntilWorkerExit parks the supervisor, without reaping, until
// the worker's exit is pending or the bound elapses, so the group
// verification that follows runs against an exited-but-unreaped child. It
// is reachable only through the test-fault environment
// (SR_F03_TEST_FAULT=exit-before-verify), which production spawns never
// carry.
func supTestParkedUntilWorkerExit(pid int) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		terminal, _ := supObserveWorkerExit(pid)
		if terminal {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func errnoOf(err error) syscall.Errno {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return syscall.EIO
}

func verifySupDescriptors() error {
	for fd := 3; fd <= 5; fd++ {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0); errno != 0 {
			return fmt.Errorf("supervisor descriptor %d invalid: %v", fd, errno)
		}
	}
	return nil
}

// supExitClass summarises the exit status recorded by the worker's single
// Wait. It reads that recorded state only and never touches a process ID.
func supExitClass(ps *os.ProcessState) string {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
		switch {
		case ws.Signaled():
			return fmt.Sprintf("signaled:%d", ws.Signal())
		case ws.Exited():
			return fmt.Sprintf("exited:%d", ws.ExitStatus())
		}
	}
	return "unknown"
}

// supDiagText bounds a diagnostic string and escapes anything that is not
// printable text, so a garbled frame can put neither control characters nor
// long content on the diagnostic line.
func supDiagText(text string) string {
	r := []rune(text)
	if len(r) > 96 {
		text = string(r[:96]) + "..."
	}
	return fmt.Sprintf("%q", text)
}
