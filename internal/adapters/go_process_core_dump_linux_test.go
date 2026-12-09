//go:build linux && !android

package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
)

// F03-RR-03 regression coverage for the supervisor mirror self-kill.
//
// Before the fix, the supervisor's SIG_DFL self-kill could dump core into
// its working directory — the CLI's cwd, i.e. the analyzed repository —
// whenever RLIMIT_CORE was raised (measured on Linux with SEGV/ABRT/QUIT),
// clobbering the directory the tool promises not to modify and exposing
// worker argv/env carried in the dumped memory. The fix sets
// RLIMIT_CORE(0) immediately before the self-kill, leaving the death's
// signal classification unchanged.
//
// F03-HR-03 fixes (this revision): the test now (1) runs the whole pipeline
// in a disposable helper child whose cwd is the SUPERVISOR's cwd, (2)
// ASSERTS the non-vacuity proof — the worker's own core must exist beside
// the readiness file, otherwise the run is SKIPped as NOT RUN instead of
// silently passing, and (3) returns normally instead of os.Exit(0) so the
// helper's t.TempDir cleanup removes the worker's core files (the previous
// shape leaked three multi-MB cores into $TMPDIR on every run). The parent
// verifies with a before/after census that no helper-owned temporary
// directory remains.
//
// A core_pattern that pipes ('|') or writes to an absolute path ('/') would
// not place the file in the crashing process's cwd; those environments are
// skipped and recorded as NOT RUN. darwin core files are NOT RUN (host
// /cores); see TestSupervisorMirrorClassificationOnDarwin for the darwin
// scope and TestSupervisorMirrorCoreLimitStatic /
// TestGoProcessWorkerCoreLimitNotInherited for the OS-independent pins.
func TestSupervisorMirrorCoreDumpSuppressedLinux(t *testing.T) {
	pattern, err := os.ReadFile("/proc/sys/kernel/core_pattern")
	if err != nil {
		t.Skipf("core_pattern unavailable (%v); core suppression NOT RUN", err)
	}
	p := strings.TrimSpace(string(pattern))
	if strings.HasPrefix(p, "|") || strings.HasPrefix(p, "/") {
		t.Skipf("core_pattern %q redirects dumps away from the cwd; core suppression NOT RUN", p)
	}
	t.Logf("core_pattern = %q", p)

	for _, sig := range []syscall.Signal{syscall.SIGSEGV, syscall.SIGABRT, syscall.SIGQUIT} {
		t.Run(signalName(sig), func(t *testing.T) {
			// Owned-temp census: the helper's t.TempDir dirs are named
			// after the helper test and live under the shared TMPDIR.
			before := helperTempDirs(t)
			supDir := t.TempDir()
			_ = dirNames(t, supDir) // baseline; asserted below via diff

			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			helper := exec.Command(bin, "-test.run=^TestCoreDumpChild$")
			helper.Env = append(os.Environ(),
				"SR_F03_CORE_CHILD=1",
				"STATERIPPLE_PROCESS_SIGNAL="+fmt.Sprint(int(sig)))
			helper.Dir = supDir
			out, err := helper.CombinedOutput()
			if err != nil {
				t.Fatalf("helper child: %v\n%s", err, out)
			}
			if strings.Contains(string(out), "PROBE limit-zero") {
				t.Skipf("hard RLIMIT_CORE is 0 (core dumps disabled host-wide); core suppression NOT RUN for %v", sig)
			}

			after := dirNames(t, supDir)
			if len(after) != 0 {
				t.Fatalf("supervisor working directory gained files: %v", after)
			}

			// Non-vacuity is an assertion (F03-HR-03): the worker died by
			// the same signal under the same raised limit, so a core
			// beside the readiness file proves this environment actually
			// dumps cores. Without it the suppression result is meaningless
			// and the run is NOT RUN, not PASS.
			coreLine := ""
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "PROBE worker-core ") {
					coreLine = strings.TrimSpace(line)
					break
				}
			}
			if coreLine == "" {
				t.Skipf("worker produced no core for %v (environment does not dump cores to the cwd); suppression NOT RUN", sig)
			}
			t.Logf("non-vacuous: %s", coreLine)

			// Cleanup verification: the helper owns its temporary tree
			// (t.TempDir under the shared TMPDIR, named after the test);
			// after a clean helper exit none of them may remain.
			leaked := diffTempDirs(before, helperTempDirs(t))
			if len(leaked) != 0 {
				t.Fatalf("helper leaked temporary directories (cores must be cleaned by the helper's t.TempDir cleanup): %v", leaked)
			}
		})
	}
}

// helperTempDirs lists the helper-owned temporary directories under the
// shared TMPDIR (t.TempDir names them after the running test).
func helperTempDirs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "TestCoreDumpChild") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func diffTempDirs(before, after []string) []string {
	set := make(map[string]bool, len(before))
	for _, n := range before {
		set[n] = true
	}
	var added []string
	for _, n := range after {
		if !set[n] {
			added = append(added, n)
		}
	}
	sort.Strings(added)
	return added
}

// TestCoreDumpChild is the disposable helper for
// TestSupervisorMirrorCoreDumpSuppressedLinux. It raises RLIMIT_CORE to the
// inherited hard limit, runs the real supervised pipeline with a worker
// that dies by STATERIPPLE_PROCESS_SIGNAL, asserts the classification, and
// reports whether the worker's directory contains a core file. It returns
// silently unless activated via SR_F03_CORE_CHILD=1. On the success path it
// RETURNS NORMALLY (F03-HR-03): go's t.TempDir cleanup then removes the
// worker's core files — the previous os.Exit(0) skipped that cleanup and
// leaked three cores per run into the shared TMPDIR; the parent verifies
// with a temp-dir census that nothing remains.
func TestCoreDumpChild(t *testing.T) {
	if os.Getenv("SR_F03_CORE_CHILD") != "1" {
		return
	}
	sigNum := 0
	if _, err := fmt.Sscan(os.Getenv("STATERIPPLE_PROCESS_SIGNAL"), &sigNum); err != nil {
		fmt.Printf("PROBE error signal-env %v\n", err)
		os.Exit(3)
	}
	sig := syscall.Signal(sigNum)

	// Raise the soft limit to the inherited hard limit so an unsuppressed
	// core dump is certain wherever the kernel would write one.
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &rl); err != nil {
		fmt.Printf("PROBE error getrlimit %v\n", err)
		os.Exit(3)
	}
	if rl.Max == 0 {
		// F03-FM-05: a zero hard limit is an environment property (core
		// dumps disabled host-wide), not a product failure. Report it and
		// return normally so the parent records NOT RUN instead of FAIL.
		fmt.Printf("PROBE limit-zero\n")
		return
	}
	if rl.Cur < rl.Max {
		rl.Cur = rl.Max
		if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &rl); err != nil {
			fmt.Printf("PROBE error setrlimit %v\n", err)
			os.Exit(3)
		}
	}

	workerDir := t.TempDir()
	ready := filepath.Join(workerDir, "r")
	ctx := context.Background()
	cmd := signalFixture(t, ctx, sig, ready)
	cmd.Dir = workerDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := runGoProcess(ctx, cmd)
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		fmt.Printf("PROBE error classification %v (%T)\n", err, err)
		os.Exit(3)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != sig {
		fmt.Printf("PROBE error mirror-status %v\n", err)
		os.Exit(3)
	}

	// Report whether the worker's death actually produced a core (the
	// readiness file and the core both live in workerDir, which this
	// helper's t.TempDir owns and removes on normal return).
	for _, name := range dirNames(t, workerDir) {
		if strings.HasPrefix(name, "core") {
			fmt.Printf("PROBE worker-core %s\n", name)
			break
		}
	}
	// Normal return: t.TempDir cleanup deletes the core and the readiness
	// file — the helper owns workerDir and nothing else.
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func diffNames(before, after []string) []string {
	set := make(map[string]bool, len(before))
	for _, n := range before {
		set[n] = true
	}
	var added []string
	for _, n := range after {
		if !set[n] {
			added = append(added, n)
		}
	}
	sort.Strings(added)
	return added
}
