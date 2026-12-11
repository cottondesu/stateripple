//go:build (darwin && !ios) || (linux && !android)

package adapters

// Test fixtures publish their identity in pidfiles of the form "pid pgid".
// A fixture writes its pidfile through writeFixturePidfile and keeps an
// exclusive flock on that file until it exits. The lock is AUXILIARY
// evidence only: it tells whether the writer of this very file is still
// alive, so a "pid pgid" pair read from a lock-held file cannot belong to
// a reused pid. The lock alone proves nothing about process-group
// ownership, about a permission to signal, or about reaping. Callers
// combine it with their own launch record, the reported group relation
// and a liveness or reaping observation of the process itself.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

var fixtureLocks struct {
	sync.Mutex
	byPath map[string]*os.File
}

// writeFixturePidfile records "pid pgid" under an exclusive lock that the
// writing process holds until it exits. The content is written after the
// lock is held, so a readable pidfile is always one whose writer is
// identified by the lock.
func writeFixturePidfile(t testing.TB, path string, pid, group int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("fixture pidfile %s: %v", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("fixture pidfile %s: flock: %v", path, err)
	}
	if _, err := fmt.Fprintf(f, "%d %d\n", pid, group); err != nil {
		t.Fatalf("fixture pidfile %s: write: %v", path, err)
	}
	fixtureLocks.Lock()
	if fixtureLocks.byPath == nil {
		fixtureLocks.byPath = map[string]*os.File{}
	}
	fixtureLocks.byPath[path] = f
	fixtureLocks.Unlock()
}

// releaseFixturePidfile drops a lock taken by this process itself. It is
// for tests that hold a fixture lock in-process; a real fixture releases
// its lock by exiting.
func releaseFixturePidfile(t testing.TB, path string) {
	t.Helper()
	fixtureLocks.Lock()
	f := fixtureLocks.byPath[path]
	delete(fixtureLocks.byPath, path)
	fixtureLocks.Unlock()
	if f == nil {
		t.Fatalf("no in-process fixture lock for %s", path)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("fixture pidfile %s: unlock: %v", path, err)
	}
	f.Close()
}

// fixtureAlive reports whether the writer of a fixture pidfile still
// holds its lock. known is false when the file is missing or its lock
// state cannot be determined; such a file is never evidence of anything.
func fixtureAlive(path string) (alive, known bool) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false, true
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return true, true
	}
	return false, false
}

// readPidfile reads "pid pgid" from a fixture pidfile.
func readPidfile(path string) (pid, group int, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscan(string(data), &pid, &group); err != nil {
		return 0, 0, fmt.Errorf("pidfile %s: %w", path, err)
	}
	if pid <= 1 || group <= 1 {
		return 0, 0, fmt.Errorf("pidfile %s: pid %d group %d", path, pid, group)
	}
	return pid, group, nil
}

// fixtureResidue lists the fixture pidfiles whose writer is still alive.
func fixtureResidue(files ...string) []string {
	var residue []string
	for _, path := range files {
		pid, group, err := readPidfile(path)
		if err != nil {
			continue
		}
		if alive, known := fixtureAlive(path); known && alive {
			residue = append(residue, fmt.Sprintf("%s: pid %d group %d still holds its pidfile lock", path, pid, group))
		}
	}
	return residue
}

// cleanupOwnedFixtures never signals. It reports, and fails the test on,
// every fixture of this test that is still alive when the test is over.
// A fixture is ended only through what the test itself holds for it: the
// *exec.Cmd handle of a direct child, or the control channel of a fixture
// hub (go_process_fixture_control_test.go). A pidfile, even one whose lock
// is held, is a point-in-time observation: between that observation and a
// signal by number the pid may name a different process, so a pidfile is
// never a licence to signal a pid or a process group.
func cleanupOwnedFixtures(t testing.TB, files ...string) {
	t.Helper()
	residue := fixtureResidue(files...)
	if len(residue) != 0 {
		t.Errorf("cleanup: fixtures still alive; no signal was sent:\n%s", strings.Join(residue, "\n"))
	}
}

// errorRecorder collects Errorf calls so that a test can check what a
// cleanup reports without failing itself.
type errorRecorder struct {
	testing.TB
	errs []string
}

func (r *errorRecorder) Errorf(format string, args ...interface{}) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// TestFixturePidfileLockIdentity checks what the fixture pidfile lock does
// and does not establish, and that the cleanup never signals: not on the
// evidence of an unlocked file that names this very test binary, and not
// on the evidence of a live fixture whose pidfile names this test binary's
// group. A live fixture is reported; ending it is left to the handle or
// control channel the test holds for it.
func TestFixturePidfileLockIdentity(t *testing.T) {
	dir := t.TempDir()
	self := os.Getpid()
	group, err := syscall.Getpgid(self)
	if err != nil {
		t.Fatal(err)
	}

	// (a) A live fixture that leads its own group.
	leader := filepath.Join(dir, "leader")
	cmd := exec.Command(os.Args[0], "-test.run=^TestGoProcessFixture$")
	cmd.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE=block", "STATERIPPLE_PROCESS_READY="+leader)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	pid, pgroup := readyProcess(t, leader)
	if pid != pgroup {
		t.Fatalf("fixture %d is not the leader of its group %d", pid, pgroup)
	}
	if alive, known := fixtureAlive(leader); !known || !alive {
		t.Fatalf("fixtureAlive(%s) = %t, %t; want the live writer to hold the lock", leader, alive, known)
	}
	if res := fixtureResidue(leader); len(res) != 1 {
		t.Fatalf("fixtureResidue = %q, want the live fixture", res)
	}

	// (b) An unlocked pidfile that names this test binary and its group:
	// the lock is free, so nothing is known about the pid and the cleanup
	// must not signal. A signal here would end this test.
	unlocked := filepath.Join(dir, "unlocked")
	if err := os.WriteFile(unlocked, []byte(fmt.Sprintf("%d %d\n", self, group)), 0o600); err != nil {
		t.Fatal(err)
	}
	if alive, known := fixtureAlive(unlocked); alive || !known {
		t.Fatalf("fixtureAlive(%s) = %t, %t; want no live writer", unlocked, alive, known)
	}
	if res := fixtureResidue(unlocked); len(res) != 0 {
		t.Fatalf("fixtureResidue = %q, want none for an unlocked file", res)
	}
	cleanupOwnedFixtures(t, unlocked)

	// (c) A lock held by this process reads as alive, and releasing it in
	// this process is the only way it ends here.
	inProcess := filepath.Join(dir, "in-process")
	writeFixturePidfile(t, inProcess, self, group)
	if alive, known := fixtureAlive(inProcess); !known || !alive {
		t.Fatalf("fixtureAlive(%s) = %t, %t; want the in-process lock to be seen", inProcess, alive, known)
	}
	if res := fixtureResidue(inProcess); len(res) != 1 {
		t.Fatalf("fixtureResidue = %q, want the in-process lock", res)
	}
	releaseFixturePidfile(t, inProcess)
	if alive, known := fixtureAlive(inProcess); alive || !known {
		t.Fatalf("fixtureAlive(%s) = %t, %t after the release; want no live writer", inProcess, alive, known)
	}

	// (d) The cleanup reports a live fixture and never signals it. The
	// leader this test launched is still alive afterwards and ends only
	// through the handle this test holds for it.
	rec := &errorRecorder{TB: t}
	cleanupOwnedFixtures(rec, leader, inProcess)
	if len(rec.errs) != 1 || !strings.Contains(rec.errs[0], leader) {
		t.Fatalf("cleanup errors = %q, want one report naming the live leader %s", rec.errs, leader)
	}
	if alive, known := fixtureAlive(leader); !known || !alive {
		t.Fatalf("fixtureAlive(%s) = %t, %t after a cleanup that must not signal; want the leader still alive", leader, alive, known)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("ending the leader through the test's own handle: %v", err)
	}
	_ = cmd.Wait()
	rec = &errorRecorder{TB: t}
	cleanupOwnedFixtures(rec, leader, inProcess)
	if len(rec.errs) != 0 {
		t.Fatalf("cleanup errors = %q after the leader ended; want none", rec.errs)
	}
}
