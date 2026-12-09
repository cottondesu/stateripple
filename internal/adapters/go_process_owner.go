//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"errors"
	"sync"
	"syscall"
)

// The F-03 wait-ownership contract, ported verbatim in semantics from the
// 2026-11-01 isolated proof (.audit/f03-wait-ownership-glm-20261101).
// Process lifecycle, signal authorization, and handle lifecycle are three
// distinct state spaces: the sole-wait admission is atomic, ECHILD never
// confirms a reap, signal revocation is irreversible, and a normal report
// exists only for an evidenced reap of the direct child. Pure model: no OS
// calls, so every transition is deterministically testable.

type goOwnerLifecycle uint8

const (
	ownerNotStarted goOwnerLifecycle = iota
	ownerStarted
	ownerExitObserved
	ownerWaitStarted
	ownerWaitReturned
	ownerReapConfirmed
	ownerOwnershipLost
	ownerFinalizationPending
	ownerFinalized
	ownerFatalUnreaped
)

func (l goOwnerLifecycle) String() string {
	switch l {
	case ownerNotStarted:
		return "NOT_STARTED"
	case ownerStarted:
		return "STARTED"
	case ownerExitObserved:
		return "EXIT_OBSERVED"
	case ownerWaitStarted:
		return "WAIT_STARTED"
	case ownerWaitReturned:
		return "WAIT_RETURNED"
	case ownerReapConfirmed:
		return "REAP_CONFIRMED"
	case ownerOwnershipLost:
		return "OWNERSHIP_LOST"
	case ownerFinalizationPending:
		return "FINALIZATION_PENDING"
	case ownerFinalized:
		return "FINALIZED"
	case ownerFatalUnreaped:
		return "FATAL_UNREAPED"
	}
	return "UNKNOWN"
}

// goOwnerSignalAuth is the signal-authorization state space. Signals are
// authorized only for a live owned direct child; revocation is terminal and
// irreversible (I-06, I-07).
type goOwnerSignalAuth uint8

const (
	ownerAuthNotAuthorized goOwnerSignalAuth = iota
	ownerAuthAuthorized
	ownerAuthRevoked
)

// goOwnerHandle is the handle-lifecycle state space (I-08).
type goOwnerHandle uint8

const (
	ownerHandleValid goOwnerHandle = iota
	ownerHandleReleaseEligible
	ownerHandleReleased
)

// Owner-machine sentinel causes.
var (
	errOwnerWaitBeforeStart    = errors.New("wait before STARTED refused")
	errOwnerDuplicateWaitStart = errors.New("second wait start refused; sole wait owner already admitted")
	errOwnerNoStartedWait      = errors.New("wait return does not correspond to a started wait")
	errOwnerDuplicateReturn    = errors.New("duplicate wait return refused")
	errOwnerSignalRevoked      = errors.New("signal authorization revoked (ownership lost/terminal/released)")
	errOwnerECHILDNotReap      = errors.New("ECHILD is ownership loss, never reap confirmation")
	errOwnerReleaseNotEligible = errors.New("handle release requires terminal state (returned wait or blocked-unsafe)")
	errOwnerAlreadyReleased    = errors.New("handle already released; no future use permitted")
	errOwnerUseAfterRelease    = errors.New("operation refused on released handle")
	errOwnerReapUnattributed   = errors.New("wait returned without reap attribution")
)

// goOwnerIdentity is the independently evaluated wait-authorization
// evidence. It is asserted by the caller from OS facts, never guessed.
type goOwnerIdentity struct {
	DirectChild    bool // target is the caller's own direct child (exec.Cmd child)
	SoleOwner      bool // exactly one wait owner; no competing waiter
	OSWaitRight    bool // the OS grants this caller the wait right over the child
	NotAlreadyReap bool // no prior terminal collection of this identity is known
	ReuseSafe      bool // identity cannot be confounded by PID reuse (own-child wait4 or pidfd handle)
	CmdConsistent  bool // consistent with exec.Cmd internal state (no Cmd.Wait started yet)
}

func (w goOwnerIdentity) allTrue() bool {
	return w.DirectChild && w.SoleOwner && w.OSWaitRight && w.NotAlreadyReap && w.ReuseSafe && w.CmdConsistent
}

type goOwnerTrace struct {
	Event string
	From  goOwnerLifecycle
	To    goOwnerLifecycle
	Note  string
}

// goOwner is the mutex-protected tri-state model of one direct child.
type goOwner struct {
	mu       sync.Mutex
	life     goOwnerLifecycle
	auth     goOwnerSignalAuth
	handle   goOwnerHandle
	waitReqs int // wait demands observed
	starts   int // real wait admissions; invariant: <= 1
	returns  int
	reaped   bool
	err      error
	report   bool
	trace    []goOwnerTrace
}

func newGoOwner() *goOwner {
	return &goOwner{life: ownerNotStarted, auth: ownerAuthNotAuthorized, handle: ownerHandleValid}
}

func (c *goOwner) mark(event string, to goOwnerLifecycle, note string) {
	c.trace = append(c.trace, goOwnerTrace{event, c.life, to, note})
	c.life = to
}

// startSuccess: NOT_STARTED -> STARTED; signaling authorized.
func (c *goOwner) startSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.life != ownerNotStarted {
		return
	}
	c.mark("start_success", ownerStarted, "")
	c.auth = ownerAuthAuthorized
}

// startFailure: NOT_STARTED -> FINALIZED with fatal cause; no process ever
// existed, so signaling stays revoked and no report may exist (I-09).
func (c *goOwner) startFailure(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.life != ownerNotStarted {
		return
	}
	c.mark("start_failure", ownerFinalized, "fatal")
	c.err = errors.Join(c.err, cause)
	c.auth = ownerAuthRevoked
}

// exitObserved: STARTED -> EXIT_OBSERVED via a non-destructive observation
// (waitid WNOWAIT). Signal authorization is unchanged; the sole wait has
// still not started.
func (c *goOwner) exitObserved() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.life != ownerStarted {
		return false
	}
	c.mark("exit_observed", ownerExitObserved, "non-destructive")
	return true
}

// beginWait performs the atomic sole-wait admission (I-01..I-03). Without
// complete identity evidence the wait never starts: the contract blocks
// unsafely and becomes fatal (I-16) instead of inventing an indefinite wait.
func (c *goOwner) beginWait(id goOwnerIdentity) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waitReqs++
	switch {
	case c.life == ownerNotStarted || c.life == ownerFinalized:
		return errOwnerWaitBeforeStart
	case c.handle == ownerHandleReleased:
		return errOwnerUseAfterRelease
	case c.starts > 0:
		return errOwnerDuplicateWaitStart
	}
	if !id.allTrue() {
		c.mark("wait_blocked_unsafe", ownerOwnershipLost, "identity evidence incomplete; no wait started")
		c.auth = ownerAuthRevoked
		c.handle = ownerHandleReleaseEligible
		c.err = errors.Join(c.err, errOwnerWaitBeforeStart, errors.New("unsafe first wait blocked"))
		return errOwnerWaitBeforeStart
	}
	c.mark("wait_started", ownerWaitStarted, "sole owner admitted")
	c.starts = 1
	// Signaling stays authorized while the sole wait is in flight: the
	// target is still the owned live child, and a cancel arriving during
	// the wait must be able to stop it through the owner. Authorization is
	// revoked when the wait returns or ownership is lost.
	return nil
}

// waitReturned records the single return. reaped evidence must come from
// actual OS collection of the exact child identity. ECHILD forces
// reaped=false and OWNERSHIP_LOST (I-04, I-05, I-15).
func (c *goOwner) waitReturned(reaped bool, err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.starts == 0 {
		return errOwnerNoStartedWait
	}
	if c.returns > 0 {
		return errOwnerDuplicateReturn
	}
	c.returns = 1
	if errors.Is(err, syscall.ECHILD) {
		reaped = false
		c.mark("wait_echild", ownerOwnershipLost, "ECHILD")
		c.err = errors.Join(c.err, err, errOwnerECHILDNotReap)
		c.handle = ownerHandleReleaseEligible
		c.auth = ownerAuthRevoked
		return c.err
	}
	c.reaped = reaped
	if reaped {
		c.mark("wait_returned_reaped", ownerReapConfirmed, "collection evidence attributed")
	} else {
		c.mark("wait_returned_unreaped", ownerWaitReturned, "no collection evidence")
		if err == nil {
			err = errOwnerReapUnattributed
		}
		c.err = errors.Join(c.err, err)
	}
	c.handle = ownerHandleReleaseEligible
	c.auth = ownerAuthRevoked
	return c.err
}

// loseOwnership records permanent loss (foreign reap evidence, observer
// ECHILD). Sticky and irreversible (I-06, I-07). A wait already started may
// still return and be recorded; the loss cause is never cleared.
func (c *goOwner) loseOwnership(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.life == ownerFinalized || c.life == ownerFatalUnreaped || c.life == ownerNotStarted {
		return
	}
	c.mark("ownership_lost", ownerOwnershipLost, "sticky")
	c.err = errors.Join(c.err, cause)
	c.auth = ownerAuthRevoked
}

// cancel records a cancellation cause and moves a still-live contract into
// finalization pending. It never signals or waits anything itself.
func (c *goOwner) cancel(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.life {
	case ownerNotStarted, ownerFinalized, ownerFatalUnreaped, ownerOwnershipLost, ownerFinalizationPending:
		c.err = errors.Join(c.err, cause)
		return
	}
	c.mark("cancel", ownerFinalizationPending, "canceled")
	c.err = errors.Join(c.err, cause)
}

// ipcLost records parent<->supervisor IPC loss: fatal identity, finalization
// pending.
func (c *goOwner) ipcLost(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.life {
	case ownerNotStarted, ownerFinalized, ownerFatalUnreaped, ownerFinalizationPending:
		c.err = errors.Join(c.err, cause)
		return
	}
	c.mark("ipc_lost", ownerFinalizationPending, "fatal: ipc lost")
	c.err = errors.Join(c.err, cause)
}

// signalAllowed gates every signal attempt: handle-only signaling of a live
// owned child whose sole wait has not returned and whose handle is valid.
func (c *goOwner) signalAllowed() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.auth != ownerAuthAuthorized:
		return errOwnerSignalRevoked
	case c.handle == ownerHandleReleased:
		return errOwnerSignalRevoked
	case c.life == ownerWaitReturned || c.life == ownerReapConfirmed || c.life == ownerOwnershipLost || c.life == ownerFinalized || c.life == ownerFatalUnreaped:
		return errOwnerSignalRevoked
	}
	return nil
}

func (c *goOwner) waitInProgress() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.starts == 1 && c.returns == 0
}

// canRelease: bookkeeping release requires a returned wait or the
// blocked-unsafe terminal; never mid-wait, never before evidence.
func (c *goOwner) canRelease() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handle == ownerHandleReleased {
		return false
	}
	return c.handle == ownerHandleReleaseEligible
}

// releaseHandle is bookkeeping only: it never collects, signals, or waits.
// After it, no wait start, return attribution, or signal is permitted (I-08).
func (c *goOwner) releaseHandle() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.handle == ownerHandleReleased:
		return errOwnerAlreadyReleased
	case c.handle != ownerHandleReleaseEligible:
		return errOwnerReleaseNotEligible
	}
	c.handle = ownerHandleReleased
	return nil
}

// finalize closes the contract. FINALIZED is legal only when the direct
// child's reap was evidenced and no fatal cause exists; every other ending
// (including a reaped child with a prior fatal cause) is FATAL_UNREAPED and
// produces no report (I-09, I-10, I-15).
func (c *goOwner) finalize() {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.life {
	case ownerFinalized, ownerFatalUnreaped:
		return
	case ownerNotStarted:
		c.mark("finalize", ownerFatalUnreaped, "never started")
		c.report = false
		return
	}
	if c.reaped && c.err == nil && c.life == ownerReapConfirmed {
		c.mark("finalize", ownerFinalized, "normal report")
		c.report = true
		return
	}
	c.mark("finalize", ownerFatalUnreaped, "no report on fatal path")
	c.report = false
}

func (c *goOwner) reportValue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.report
}

// goOwnerState is a copied snapshot for diagnostics.
type goOwnerState struct {
	Life     goOwnerLifecycle
	Auth     goOwnerSignalAuth
	Handle   goOwnerHandle
	WaitReqs int
	Starts   int
	Returns  int
	Reaped   bool
	Fatal    bool
	Report   bool
	Err      error
	Trace    []goOwnerTrace
}

func (c *goOwner) snapshot() goOwnerState {
	c.mu.Lock()
	defer c.mu.Unlock()
	tr := make([]goOwnerTrace, len(c.trace))
	copy(tr, c.trace)
	return goOwnerState{
		Life: c.life, Auth: c.auth, Handle: c.handle,
		WaitReqs: c.waitReqs, Starts: c.starts, Returns: c.returns,
		Reaped: c.reaped, Fatal: c.err != nil, Report: c.report,
		Err: c.err, Trace: tr,
	}
}
