//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"errors"
	"sync"
	"syscall"
	"testing"
)

// The F-03 owner machine enforces the state invariants I-01..I-16 that the
// adopted contract requires. These tests are the deterministic core of the
// WAIT-xx / R-xx matrix that cannot be exercised with real processes.

func fullIdentity() goOwnerIdentity {
	return goOwnerIdentity{DirectChild: true, SoleOwner: true, OSWaitRight: true, NotAlreadyReap: true, ReuseSafe: true, CmdConsistent: true}
}

func startedOwner() *goOwner {
	c := newGoOwner()
	c.startSuccess()
	return c
}

func TestGoOwnerI01NoWaitBeforeStart(t *testing.T) {
	c := newGoOwner()
	if err := c.beginWait(fullIdentity()); !errors.Is(err, errOwnerWaitBeforeStart) {
		t.Fatalf("wait before start: err = %v", err)
	}
	if s := c.snapshot(); s.Starts != 0 || s.Life != ownerNotStarted {
		t.Fatalf("state changed before start: %+v", s)
	}

	// start-failure row: FINALIZED, revoked, no report (own PART D row).
	f := newGoOwner()
	f.startFailure(errors.New("exec: no such file"))
	if s := f.snapshot(); s.Life != ownerFinalized || s.Auth != ownerAuthRevoked {
		t.Fatalf("start failure state: %+v", s)
	}
	if err := f.beginWait(fullIdentity()); !errors.Is(err, errOwnerWaitBeforeStart) {
		t.Fatalf("wait after start failure: err = %v", err)
	}
	f.finalize()
	if f.reportValue() {
		t.Fatal("start failure must not produce a report")
	}
	if err := f.signalAllowed(); !errors.Is(err, errOwnerSignalRevoked) {
		t.Fatalf("start failure signal: %v", err)
	}
}

func TestGoOwnerI02I03SoleAdmission(t *testing.T) {
	c := startedOwner()
	if err := c.beginWait(fullIdentity()); err != nil {
		t.Fatalf("first wait refused: %v", err)
	}
	if err := c.beginWait(fullIdentity()); !errors.Is(err, errOwnerDuplicateWaitStart) {
		t.Fatalf("second wait admitted: %v", err)
	}
	if s := c.snapshot(); s.Starts != 1 || s.WaitReqs != 2 {
		t.Fatalf("admission accounting: %+v", s)
	}

	// Contended admission: exactly one winner among many goroutines.
	c2 := startedOwner()
	var wg sync.WaitGroup
	winners := make(chan int, 32)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := c2.beginWait(fullIdentity()); err == nil {
				winners <- i
			}
		}(i)
	}
	wg.Wait()
	close(winners)
	n := 0
	for range winners {
		n++
	}
	if n != 1 {
		t.Fatalf("contended admissions = %d, want 1", n)
	}
	if s := c2.snapshot(); s.Starts != 1 {
		t.Fatalf("starts = %d, want 1", s.Starts)
	}
	// Signaling stays authorized while the sole wait is in flight so a
	// cancel during the wait can still stop the owned child.
	if err := c2.signalAllowed(); err != nil {
		t.Fatalf("signal during wait: %v", err)
	}
}

func TestGoOwnerI04ReapRequiresEvidence(t *testing.T) {
	c := startedOwner()
	if err := c.beginWait(fullIdentity()); err != nil {
		t.Fatal(err)
	}
	// Unattributed return (no error, no evidence) is a fatal contract
	// violation, never success.
	if err := c.waitReturned(false, nil); !errors.Is(err, errOwnerReapUnattributed) {
		t.Fatalf("unattributed return: %v", err)
	}
	c.finalize()
	if c.reportValue() {
		t.Fatal("unattributed return must not report")
	}
	if s := c.snapshot(); s.Life != ownerFatalUnreaped {
		t.Fatalf("life = %s", s.Life)
	}
}

func TestGoOwnerI05ECHILDIsNeverReap(t *testing.T) {
	c := startedOwner()
	c.exitObserved()
	if err := c.beginWait(fullIdentity()); err != nil {
		t.Fatal(err)
	}
	// Even a caller that wrongly claims reaped=true on ECHILD is corrected.
	if err := c.waitReturned(true, syscall.ECHILD); !errors.Is(err, syscall.ECHILD) || !errors.Is(err, errOwnerECHILDNotReap) {
		t.Fatalf("echild return: %v", err)
	}
	s := c.snapshot()
	if s.Reaped {
		t.Fatal("ECHILD recorded as reap")
	}
	if s.Life != ownerOwnershipLost {
		t.Fatalf("life = %s", s.Life)
	}
	if s.Auth != ownerAuthRevoked || s.Handle != ownerHandleReleaseEligible {
		t.Fatalf("auth/handle after echild: %d/%d", s.Auth, s.Handle)
	}
	c.finalize()
	if c.reportValue() {
		t.Fatal("ECHILD path must not report")
	}
}

func TestGoOwnerI06I07RevocationIrreversible(t *testing.T) {
	c := startedOwner()
	c.loseOwnership(syscall.ECHILD)
	if err := c.signalAllowed(); !errors.Is(err, errOwnerSignalRevoked) {
		t.Fatalf("post-loss signal: %v", err)
	}
	// Hygiene wait after loss is admitted for the sole owner: it returns
	// ECHILD and never restores authorization.
	if err := c.beginWait(fullIdentity()); err != nil {
		t.Fatalf("hygiene wait refused: %v", err)
	}
	if err := c.waitReturned(false, syscall.ECHILD); !errors.Is(err, syscall.ECHILD) {
		t.Fatalf("hygiene return: %v", err)
	}
	if err := c.signalAllowed(); !errors.Is(err, errOwnerSignalRevoked) {
		t.Fatal("signal re-authorized after hygiene wait")
	}
	// No later transition restores authorization (I-07).
	c.cancel(errors.New("late cancel"))
	c.finalize()
	if err := c.signalAllowed(); !errors.Is(err, errOwnerSignalRevoked) {
		t.Fatal("signal re-authorized at finalize")
	}
	if c.reportValue() {
		t.Fatal("loss path reported")
	}
}

func TestGoOwnerI08HandleReleaseRules(t *testing.T) {
	c := startedOwner()
	if err := c.releaseHandle(); !errors.Is(err, errOwnerReleaseNotEligible) {
		t.Fatalf("premature release: %v", err)
	}
	if err := c.beginWait(fullIdentity()); err != nil {
		t.Fatal(err)
	}
	if err := c.releaseHandle(); !errors.Is(err, errOwnerReleaseNotEligible) {
		t.Fatalf("mid-wait release: %v", err)
	}
	if err := c.waitReturned(true, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.releaseHandle(); err != nil {
		t.Fatalf("eligible release: %v", err)
	}
	if err := c.releaseHandle(); !errors.Is(err, errOwnerAlreadyReleased) {
		t.Fatalf("double release: %v", err)
	}
	if err := c.beginWait(fullIdentity()); !errors.Is(err, errOwnerUseAfterRelease) {
		t.Fatalf("wait after release: %v", err)
	}
	if err := c.signalAllowed(); !errors.Is(err, errOwnerSignalRevoked) {
		t.Fatalf("signal after release: %v", err)
	}
	// Duplicate return attribution is refused.
	c2 := startedOwner()
	c2.beginWait(fullIdentity())
	if err := c2.waitReturned(true, nil); err != nil {
		t.Fatal(err)
	}
	if err := c2.waitReturned(true, nil); !errors.Is(err, errOwnerDuplicateReturn) {
		t.Fatalf("duplicate return: %v", err)
	}
}

func TestGoOwnerI09FatalNeverReports(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*goOwner)
	}{
		{"echild", func(c *goOwner) {
			c.beginWait(fullIdentity())
			c.waitReturned(false, syscall.ECHILD)
		}},
		{"ipc-lost", func(c *goOwner) {
			c.ipcLost(errSupIPC)
			c.beginWait(fullIdentity())
			c.waitReturned(true, nil)
		}},
		{"cancel-unreaped", func(c *goOwner) {
			c.cancel(errOwnerTestCanceled)
			c.beginWait(fullIdentity())
			c.waitReturned(false, errors.New("killed"))
		}},
		{"observer-pre-loss", func(c *goOwner) {
			c.loseOwnership(errors.New("observer EIO"))
			c.beginWait(fullIdentity())
			c.waitReturned(false, syscall.ECHILD)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := startedOwner()
			tc.setup(c)
			c.finalize()
			if c.reportValue() {
				t.Fatalf("%s: fatal path produced report", tc.name)
			}
			if s := c.snapshot(); s.Life != ownerFatalUnreaped {
				t.Fatalf("%s: life = %s", tc.name, s.Life)
			}
		})
	}

	// Ordinary nonzero exit WITH attributed reap is a normal report.
	c := startedOwner()
	c.beginWait(fullIdentity())
	c.waitReturned(true, execExitErrorStub{})
	c.finalize()
	if !c.reportValue() {
		t.Fatal("ordinary exit must report")
	}
	if s := c.snapshot(); s.Life != ownerFinalized {
		t.Fatalf("life = %s", s.Life)
	}
}

// errOwnerTestCanceled / errOwnerTestExitError are test-only stand-ins for
// context.Canceled and *exec.ExitError identities.
var errOwnerTestCanceled = errors.New("context canceled (test)")
var errOwnerTestExitError = execExitErrorStub{}

type execExitErrorStub struct{}

func (execExitErrorStub) Error() string { return "exit status 3" }

func TestGoOwnerI10ParentFinalizationIsNotDescendantRecovery(t *testing.T) {
	// Supervisor contract finalizes normally with a report while the
	// worker contract ends FATAL_UNREAPED: parent finalization and
	// descendant recovery are distinct (I-10).
	sup := startedOwner()
	sup.beginWait(fullIdentity())
	sup.waitReturned(true, nil)
	sup.finalize()

	worker := startedOwner()
	worker.loseOwnership(syscall.ECHILD)
	worker.beginWait(fullIdentity())
	worker.waitReturned(false, syscall.ECHILD)
	worker.finalize()

	if !sup.reportValue() {
		t.Fatal("supervisor should finalize normally")
	}
	if worker.reportValue() {
		t.Fatal("worker fatal-unreaped must not report")
	}
}

func TestGoOwnerI16BlockedUnsafeLatch(t *testing.T) {
	c := startedOwner()
	partial := fullIdentity()
	partial.ReuseSafe = false // numeric-PID-only wait: reuse-unsafe
	if err := c.beginWait(partial); !errors.Is(err, errOwnerWaitBeforeStart) {
		t.Fatalf("unsafe wait admitted: %v", err)
	}
	s := c.snapshot()
	if s.Life != ownerOwnershipLost {
		t.Fatalf("life = %s", s.Life)
	}
	if s.Auth != ownerAuthRevoked {
		t.Fatal("signal not revoked on blocked-unsafe")
	}
	if s.Handle != ownerHandleReleaseEligible {
		t.Fatal("blocked-unsafe handle not release eligible")
	}
	if s.Starts != 0 {
		t.Fatal("unsafe wait actually started")
	}
	if err := c.signalAllowed(); !errors.Is(err, errOwnerSignalRevoked) {
		t.Fatal("signal after blocked-unsafe")
	}
	c.finalize()
	if c.reportValue() {
		t.Fatal("blocked-unsafe reported")
	}
}

func TestGoOwnerStickyCauseSurvivesEvidencedReap(t *testing.T) {
	// FINALIZATION_PENDING with a fatal cause: even an evidenced reap
	// finalizes FATAL_UNREAPED and never produces a report (R- sticky
	// semantics; product runGoProcess relies on join order for identity).
	c := startedOwner()
	c.exitObserved()
	c.ipcLost(errSupIPC)
	if err := c.signalAllowed(); err != nil {
		t.Fatalf("signal must remain allowed pre-wait after ipc loss: %v", err)
	}
	if err := c.beginWait(fullIdentity()); err != nil {
		t.Fatalf("wait with identity after ipc loss refused: %v", err)
	}
	if err := c.waitReturned(true, nil); err == nil || !errors.Is(err, errSupIPC) {
		t.Fatalf("sticky cause lost: %v", err)
	}
	c.finalize()
	if c.reportValue() {
		t.Fatal("sticky fatal path reported")
	}
	if s := c.snapshot(); s.Life != ownerFatalUnreaped {
		t.Fatalf("life = %s", s.Life)
	}
}

func TestGoOwnerStartFailureThenSuccessPaths(t *testing.T) {
	// startSuccess after failure is ignored (machine is terminal).
	c := newGoOwner()
	c.startFailure(errors.New("boom"))
	c.startSuccess()
	if s := c.snapshot(); s.Life != ownerFinalized || s.Auth != ownerAuthRevoked {
		t.Fatalf("terminal start-failure escaped: %+v", s)
	}

	// exitObserved out of Started only; repeat observations are no-ops.
	d := startedOwner()
	if !d.exitObserved() {
		t.Fatal("first exit observation refused")
	}
	if d.exitObserved() {
		t.Fatal("second exit observation accepted")
	}
	if s := d.snapshot(); s.Life != ownerExitObserved {
		t.Fatalf("life = %s", s.Life)
	}
}
