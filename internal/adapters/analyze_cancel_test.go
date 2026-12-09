//go:build darwin || linux

package adapters

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAnalyzeCancellationBeforeCollection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s, _, err := Analyze(ctx, filepath.Join(t.TempDir(), "missing"), "HEAD")
	if !errors.Is(err, context.Canceled) || len(s.Nodes) != 0 {
		t.Fatalf("canceled analysis returned data or lost cancellation: %v", err)
	}
}

func TestAnalyzeCancellationDuringFormerEmbedsIsFatal(t *testing.T) {
	root := fixture(t, basicFiles())
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim, ready := t.TempDir(), filepath.Join(t.TempDir(), "ready")
	script := "#!/bin/sh\nif [ \"$2\" = cat-file ]; then\n: > \"$STATERIPPLE_CANCEL_READY\"\nexec sleep 4\nfi\nexec \"$STATERIPPLE_REAL_GIT\" \"$@\"\n"
	writeFile(t, shim, "git", script)
	if err := os.Chmod(filepath.Join(shim, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STATERIPPLE_REAL_GIT", git)
	t.Setenv("STATERIPPLE_CANCEL_READY", ready)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		s, _, err := Analyze(ctx, root, "HEAD")
		if len(s.Nodes) != 0 {
			done <- errors.New("canceled collection retained a snapshot")
			return
		}
		done <- err
	}()
	until := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("analysis ended before base collection: %v", err)
		default:
		}
		if time.Now().After(until) {
			t.Fatal("base collector did not become ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("base cancellation downgraded to incomplete: %v", err)
	}
}
