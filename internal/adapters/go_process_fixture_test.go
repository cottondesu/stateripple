//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func processFixture(t *testing.T, ctx context.Context, mode, ready string) *exec.Cmd {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := newGoProcess(ctx)
	cmd.Path = bin
	cmd.Args = []string{bin, "-test.run=^TestGoProcessFixture$"}
	cmd.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE="+mode, "STATERIPPLE_PROCESS_READY="+ready)
	return cmd
}

func TestGoProcessFixture(t *testing.T) {
	mode := os.Getenv("STATERIPPLE_PROCESS_FIXTURE")
	if mode == "" {
		return
	}
	ready := os.Getenv("STATERIPPLE_PROCESS_READY")
	// A test that offers a control channel gets this fixture's connection
	// before it starts children or writes any pidfile, so the test can stop
	// it cooperatively even if it never becomes "ready".
	fixtureServeControl()
	if os.Getenv("STATERIPPLE_FIXTURE_DELAY_READY_POINT") != "before-pidfile" {
		fixtureDelayReady()
	}
	if mode == "success" {
		fmt.Fprint(os.Stdout, "stdout bytes")
		fmt.Fprint(os.Stderr, "stderr bytes")
		os.Exit(0)
	}
	if mode == "failure" {
		os.Exit(7)
	}
	if mode == "report-core-limit" {
		// F03-HR-03: the worker reports its own current RLIMIT_CORE so the
		// parent can prove the supervisor never clamps the worker's dump
		// budget (file-generation-free inheritance check).
		var rl syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &rl); err != nil {
			fmt.Fprintf(os.Stdout, "RLIMIT_CORE error %v\n", err)
			os.Exit(3)
		}
		fmt.Fprintf(os.Stdout, "RLIMIT_CORE cur=%d max=%d\n", rl.Cur, rl.Max)
		os.Exit(0)
	}
	if mode == "tree" || mode == "pipe" || mode == "pipe-failure" {
		child := exec.Command(os.Args[0], "-test.run=^TestGoProcessFixture$")
		child.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE=block", "STATERIPPLE_PROCESS_READY="+ready+".child", "STATERIPPLE_FIXTURE_ROLE=child", "STATERIPPLE_FIXTURE_DELAY_READY_MS=0", "STATERIPPLE_FIXTURE_READY_GATE=")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fixtureOwnChild(child)
		if mode == "pipe-failure" {
			os.Exit(7)
		}
		if mode == "pipe" {
			os.Exit(0)
		}
	}
	if mode == "tree-ready-moved" {
		// A worker that keeps a live member in its original process
		// group, then joins a group the supervisor does not own and waits
		// for that member: the supervisor's group verification sees a
		// PGID it did not create while the worker is still alive.
		child := exec.Command(os.Args[0], "-test.run=^TestGoProcessFixture$")
		child.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE=block", "STATERIPPLE_PROCESS_READY="+ready+".child", "STATERIPPLE_PROCESS_LIFETIME=60", "STATERIPPLE_FIXTURE_ROLE=child", "STATERIPPLE_FIXTURE_DELAY_READY_MS=0", "STATERIPPLE_FIXTURE_READY_GATE=")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fixtureOwnChild(child)
		readyProcess(t, ready+".child")
		own, err := syscall.Getpgid(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		target, err := strconv.Atoi(os.Getenv("STATERIPPLE_MOVE_TO_PGID"))
		if err != nil || target <= 1 || target == own {
			os.Exit(94)
		}
		if err := syscall.Setpgid(0, target); err != nil {
			os.Exit(94)
		}
		if pgid, err := syscall.Getpgid(0); err != nil || pgid != target {
			os.Exit(94)
		}
		if err := os.WriteFile(ready+".moved", []byte(fmt.Sprintf("%d %d", os.Getpid(), target)), 0o600); err != nil {
			t.Fatal(err)
		}
		// The worker's own pidfile is written last: it releases the
		// supervisor's park, so it must already describe the moved state.
		fixtureDelayReady()
		writeFixturePidfile(t, ready, os.Getpid(), own)
		fixtureAwaitChild()
		os.Exit(0)
	}
	if mode == "tree-ready" {
		// A worker that leaves a live descendant in its own process group
		// and exits at once: the descendant survives only for as long as
		// nobody stops the group.
		child := exec.Command(os.Args[0], "-test.run=^TestGoProcessFixture$")
		child.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE=block", "STATERIPPLE_PROCESS_READY="+ready+".child", "STATERIPPLE_PROCESS_LIFETIME=60", "STATERIPPLE_FIXTURE_ROLE=child", "STATERIPPLE_FIXTURE_DELAY_READY_MS=0", "STATERIPPLE_FIXTURE_READY_GATE=")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fixtureOwnChild(child)
		readyProcess(t, ready+".child")
		group, err := syscall.Getpgid(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		fixtureDelayReady()
		writeFixturePidfile(t, ready, os.Getpid(), group)
		os.Exit(0)
	}
	group, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	fixtureDelayReady()
	writeFixturePidfile(t, ready, os.Getpid(), group)
	if mode == "stopped" {
		if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "signal-self" {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		os.Exit(9)
	}
	if mode == "signal-fatal" {
		// Die by an arbitrary fatal signal natively, exactly like a Go
		// tool crashing with SIGSEGV/SIGABRT/...: the runtime handler is
		// reset first so the default action applies (F03-IR-06 fixture).
		num, err := strconv.Atoi(os.Getenv("STATERIPPLE_PROCESS_SIGNAL"))
		if err != nil {
			t.Fatal(err)
		}
		sig := syscall.Signal(num)
		if sig != syscall.SIGKILL && sig != syscall.SIGSTOP {
			// SIGKILL/SIGSTOP cannot be reset or caught; for every other
			// signal the reset must succeed, so a failure is a test error.
			if err := resetSignalDefault(sig); err != nil {
				t.Fatalf("reset %v: %v", sig, err)
			}
		}
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		os.Exit(9)
	}
	// The default lifetime keeps every existing fixture unchanged. The
	// group-verification regression asks for longer, so that a missing
	// group stop cannot be masked by the descendant exiting on its own.
	lifetime := 4 * time.Second
	if seconds, err := strconv.Atoi(os.Getenv("STATERIPPLE_PROCESS_LIFETIME")); err == nil && seconds > 0 && seconds <= 300 {
		lifetime = time.Duration(seconds) * time.Second
	}
	time.Sleep(lifetime)
	os.Exit(0)
}

// fixtureDelayReady holds the fixture's own readiness when a test asks for
// late readiness. STATERIPPLE_FIXTURE_DELAY_READY_POINT selects where it
// applies: "after-connect" (the default, right after the control connection)
// or "before-pidfile", the point at which the worker is started and connected
// and, in the tree modes, its child has started too.
//
// STATERIPPLE_FIXTURE_READY_GATE names a file: readiness is held until the
// file appears, for at most 30 seconds, after which the fixture exits. Only a
// worker ever waits there: a child of the worker is given an empty gate, so
// the worker's own readiness is what is held. A test
// that releases the gate therefore decides exactly when the fixture becomes
// ready, whatever the machine's load. Without a gate,
// STATERIPPLE_FIXTURE_DELAY_READY_MS holds readiness for a fixed time.
func fixtureDelayReady() {
	if gate := os.Getenv("STATERIPPLE_FIXTURE_READY_GATE"); gate != "" {
		limit := time.Now().Add(30 * time.Second)
		for {
			if _, err := os.Stat(gate); err == nil {
				return
			}
			if time.Now().After(limit) {
				os.Exit(93)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	ms, err := strconv.Atoi(os.Getenv("STATERIPPLE_FIXTURE_DELAY_READY_MS"))
	if err != nil || ms <= 0 || ms > 60000 {
		return
	}
	time.Sleep(time.Duration(ms) * time.Millisecond)
}

func readyProcess(t *testing.T, path string) (int, int) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		data, err := os.ReadFile(path)
		var pid, group int
		if err == nil {
			if n, scanErr := fmt.Sscan(string(data), &pid, &group); scanErr == nil && n == 2 && pid > 1 && group > 1 {
				return pid, group
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("process did not become ready: %s", filepath.Base(path))
	return 0, 0
}

func processRunning(pid int) bool {
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if _, state, ok := strings.Cut(string(data), ") "); ok && strings.HasPrefix(state, "Z ") {
			return false
		}
	}
	return syscall.Kill(pid, 0) == nil
}

func awaitProcessStopped(t *testing.T, pid int) {
	t.Helper()
	if !processStoppedWithin(pid, 6*time.Second) {
		t.Errorf("fixture process %d remains alive", pid)
	}
}

func processStoppedWithin(pid int, budget time.Duration) bool {
	until := time.Now().Add(budget)
	for processRunning(pid) && time.Now().Before(until) {
		time.Sleep(5 * time.Millisecond)
	}
	return !processRunning(pid)
}
