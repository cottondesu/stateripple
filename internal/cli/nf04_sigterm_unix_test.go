//go:build darwin || linux

// NF-04 CLI binary integration test: SIGTERM to the analyze binary must
// cancel the running Go command, stop its process group, leave outputs
// untouched and exit 1 with a context-cancellation diagnostic. The fake Go
// command is a finite shim (exec sleep 4) so a broken feature
// self-terminates; the test signals only its own directly owned CLI process
// and never performs group cleanup itself.

package cli_test

import (
	"bytes"
	"context"
	"errors"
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

func TestNF04AnalyzeSIGTERMCancelsGoCommand(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		existing bool
	}{{"fresh output destination", false}, {"existing output destination", true}} {
		t.Run(scenario.name, func(t *testing.T) {
			bin := buildBinary(t)
			root := nf04AnalyzeRepo(t)
			shimDir, ready := nf04GoSleepShim(t)
			out := filepath.Join(t.TempDir(), "report.json")
			sentinel := []byte("existing report\n")
			if scenario.existing {
				if err := os.WriteFile(out, sentinel, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "analyze", "--format", "json", "--out", out)
			cmd.Dir = root
			cmd.Env = nf04ChildEnvWithBinDir(shimDir)
			// Dedicated group for the CLI: its Go child then gets a group of
			// its own, distinct from both the CLI group and this test's group.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.WaitDelay = 2 * time.Second
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatalf("start CLI: %v", err)
			}
			cliPID := cmd.Process.Pid
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()

			// Synchronize on the Go command's own ready signal.
			goPID := nf04AwaitReadyPID(t, ready, 8*time.Second)
			// Verify identity before signaling anything: the Go command must
			// be a live group leader in a group distinct from the CLI's and
			// this test's. Otherwise do not signal at all.
			goGroup, err := syscall.Getpgid(goPID)
			if err != nil {
				t.Fatalf("BLOCKED: resolve Go command group for PID %d: %v", goPID, err)
			}
			cliGroup, err := syscall.Getpgid(cliPID)
			if err != nil {
				t.Fatalf("BLOCKED: resolve CLI group for PID %d: %v", cliPID, err)
			}
			testGroup, err := syscall.Getpgid(os.Getpid())
			if err != nil {
				t.Fatalf("BLOCKED: resolve test group: %v", err)
			}
			if goPID <= 0 || cliPID <= 0 {
				t.Fatalf("BLOCKED: non-positive PID: go=%d cli=%d", goPID, cliPID)
			}
			if goGroup != goPID || cliGroup != cliPID {
				t.Fatalf("BLOCKED: Go command %d pgid=%d or CLI %d pgid=%d is not its own group leader; refusing to signal", goPID, goGroup, cliPID, cliGroup)
			}
			if goGroup == cliGroup || goGroup == testGroup || cliGroup == testGroup {
				t.Fatalf("BLOCKED: group identity overlap go=%d cli=%d test=%d; refusing to signal", goGroup, cliGroup, testGroup)
			}

			signalStart := time.Now()
			// SIGTERM to exactly this owned CLI process, never to a group.
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("send SIGTERM to CLI %d: %v", cliPID, err)
			}
			var waitErr error
			prompt := false
			select {
			case waitErr = <-exited:
				prompt = time.Since(signalStart) < 3*time.Second
			case <-ctx.Done():
				// Watchdog: kill only the directly owned CLI; the finite shim
				// expires by itself within four seconds.
				if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
					t.Fatalf("watchdog kill CLI %d: %v", cliPID, killErr)
				}
				waitErr = <-exited
				_, detail := nf04GoChildState(goPID)
				t.Fatalf("CLI %d ignored SIGTERM until the 10s watchdog (wait=%v, Go command %d %s, stdout=%q stderr=%q)", cliPID, waitErr, goPID, detail, stdout.String(), stderr.String())
			}
			if !prompt {
				t.Fatalf("CLI did not exit promptly after SIGTERM: %v elapsed; a natural four-second helper exit cannot pass", time.Since(signalStart))
			}
			var exit *exec.ExitError
			if !errors.As(waitErr, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("wait=%v (want exit status 1); stdout=%q stderr=%q", waitErr, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("report stdout not empty: %q", stdout.String())
			}
			body := nf04RequireOneEscapedLine(t, stderr.String())
			if !strings.Contains(body, "context canceled") {
				t.Fatalf("missing context-cancellation diagnostic: %q", body)
			}
			if scenario.existing {
				got, err := os.ReadFile(out)
				if err != nil || !bytes.Equal(got, sentinel) {
					t.Fatalf("pre-existing --out changed: %q (%v)", got, err)
				}
			} else if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("new --out destination created: %v", err)
			}
			// Cleanup evidence, bounded well under the shim's four-second
			// lifetime so a leaked helper cannot pass by expiring on its own.
			nf04RequireGoChildStopped(t, goPID, 2*time.Second)
			t.Logf("cancellation lifecycle verified: cli pid=%d pgid=%d, go command pid=%d pgid=%d, sigterm-to-exit=%v, stderr=%q", cliPID, cliGroup, goPID, goGroup, time.Since(signalStart), body)
		})
	}
}

// nf04GoSleepShim installs a minimal fake go executable that records its own
// PID to ready and then execs a four-second sleep. The first Go command
// analyze runs is `go env`, so cancellation is exercised there without any
// Go JSON.
func nf04GoSleepShim(t *testing.T) (binDir, ready string) {
	t.Helper()
	binDir = t.TempDir()
	ready = filepath.Join(binDir, "go-ready")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$$\" > %q\nexec sleep 4\n", ready)
	if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir, ready
}

// nf04AwaitReadyPID polls the shim's ready file for its PID.
func nf04AwaitReadyPID(t *testing.T, ready string, budget time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(ready)
		if err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 1 {
				return pid
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Go command did not become ready within %v: %s", budget, ready)
	return 0
}

// nf04GoChildState reports the actual liveness of pid. A Linux zombie has
// terminated: it is not running.
func nf04GoChildState(pid int) (running bool, detail string) {
	if data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")); err == nil {
		if _, state, ok := strings.Cut(string(data), ") "); ok && strings.HasPrefix(state, "Z") {
			return false, "terminated (zombie)"
		}
	}
	if err := syscall.Kill(pid, syscall.Signal(0)); err == nil {
		return true, "running"
	} else if errors.Is(err, syscall.ESRCH) {
		return false, "terminated (ESRCH)"
	} else {
		return true, fmt.Sprintf("present (signal 0 returned %v)", err)
	}
}

// nf04RequireGoChildStopped waits for the Go command to stop and fails the
// test if it still runs when the budget expires.
func nf04RequireGoChildStopped(t *testing.T, pid int, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		running, detail := nf04GoChildState(pid)
		if !running {
			t.Logf("Go command %d is %s", pid, detail)
			return
		}
		if !time.Now().Before(deadline) {
			_, detail := nf04GoChildState(pid)
			t.Fatalf("Go command %d remains %s after SIGTERM cleanup window %v", pid, detail, budget)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
