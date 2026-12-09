//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestGoProcessNormalAndStartFailure(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"success", "failure", "missing"} {
		t.Run(mode, func(t *testing.T) {
			cmd := processFixture(t, ctx, mode, "")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if mode == "missing" {
				cmd.Path = filepath.Join(t.TempDir(), "missing")
			}
			err := runGoProcess(ctx, cmd)
			switch mode {
			case "success":
				if err != nil || stdout.String() != "stdout bytes" || stderr.String() != "stderr bytes" {
					t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
				}
			case "failure":
				var exitErr *exec.ExitError
				var fatal *goExecutionError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 || errors.As(err, &fatal) {
					t.Fatalf("ordinary exit classification: %v", err)
				}
			case "missing":
				var fatal *goExecutionError
				if !errors.As(err, &fatal) || cmd.Process != nil {
					t.Fatalf("start failure: %v process=%v", err, cmd.Process)
				}
			}
		})
	}
}

func TestGoProcessCancellationKillsOwnedGroupOnly(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "unrelated")
	unrelated := processFixture(t, context.Background(), "block", ready)
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unrelated.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		if err := unrelated.Wait(); err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Error(err)
			}
		}
	})
	otherPID, otherGroup := readyProcess(t, ready)
	for _, mode := range []string{"tree", "stopped"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ready := filepath.Join(t.TempDir(), "owned")
			cmd := processFixture(t, ctx, mode, ready)
			var stdout bytes.Buffer
			cmd.Stdout = &stdout
			done := make(chan error, 1)
			go func() { done <- runGoProcess(ctx, cmd) }()
			pid, group := readyProcess(t, ready)
			if group != pid || group == otherGroup || group == syscall.Getpgrp() {
				t.Fatalf("unsafe group identity: pid=%d pgid=%d unrelated=%d", pid, group, otherGroup)
			}
			child := 0
			if mode == "tree" {
				var childGroup int
				child, childGroup = readyProcess(t, ready+".child")
				if childGroup != group {
					t.Fatalf("descendant left owned group: %d != %d", childGroup, group)
				}
			}
			start := time.Now()
			cancel()
			err := <-done
			var fatal *goExecutionError
			if !errors.Is(err, context.Canceled) || !errors.As(err, &fatal) || time.Since(start) > 3*time.Second {
				t.Errorf("cancellation: %v elapsed=%s", err, time.Since(start))
			}
			if child != 0 {
				if !processStoppedWithin(child, time.Second) {
					t.Error("descendant still running after cancellation")
				}
				awaitProcessStopped(t, child)
			}
			awaitProcessStopped(t, pid)
			if !processRunning(otherPID) {
				t.Error("unrelated group was stopped")
			}
		})
	}
}

func TestGoProcessPipeHolderWaitIsBounded(t *testing.T) {
	for _, mode := range []string{"pipe", "pipe-failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			ready := filepath.Join(t.TempDir(), "pipe")
			cmd := processFixture(t, ctx, mode, ready)
			var stdout bytes.Buffer
			cmd.Stdout = &stdout
			start := time.Now()
			err := runGoProcess(ctx, cmd)
			var fatal *goExecutionError
			if !errors.Is(err, exec.ErrWaitDelay) || !errors.As(err, &fatal) || time.Since(start) > 3500*time.Millisecond {
				t.Errorf("held pipe: %v elapsed=%s", err, time.Since(start))
			}
			child, _ := readyProcess(t, ready+".child")
			if !processRunning(child) {
				t.Error("normal child exit unexpectedly signaled the pipe holder")
			}
			awaitProcessStopped(t, child)
		})
	}
}

func TestGoProcessCancellationAfterLeaderExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	ready := filepath.Join(t.TempDir(), "pipe")
	cmd := processFixture(t, ctx, "pipe", ready)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	done := make(chan error, 1)
	go func() { done <- runGoProcess(ctx, cmd) }()
	child, _ := readyProcess(t, ready+".child")
	time.Sleep(1200 * time.Millisecond)
	start := time.Now()
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Errorf("cancel after leader exit: %v elapsed=%s", err, time.Since(start))
	}
	if !processStoppedWithin(child, time.Second) {
		t.Error("pipe holder survived cancellation after leader exit")
	}
	awaitProcessStopped(t, child)
}

func TestGoProcessWaitCancelRace(t *testing.T) {
	for i := 0; i < 50; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cmd := newGoProcess(ctx)
		cmd.Path, cmd.Args = "/bin/sh", []string{"sh", "-c", "exit 0"}
		cancelled := make(chan struct{})
		go func() {
			time.Sleep(time.Duration(i%3) * time.Millisecond)
			cancel()
			close(cancelled)
		}()
		err := runGoProcess(ctx, cmd)
		<-cancelled
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
}
