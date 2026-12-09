package adapters

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGo installs a shim `go` ahead of PATH. Behavior is driven by
// STATERIPPLE_FAKE_GO_MODE: "ok" writes stdout and stderr and exits 0,
// "fail" writes one JSON object and the root path to stderr and exits 7,
// "sleep" writes one JSON object, touches STATERIPPLE_FAKE_GO_READY, then
// stalls for far longer than any deadline under test, and "flood" writes
// past the 64 MiB stream limit and exits 0. It returns the command root.
func fakeGo(t *testing.T, mode string) string {
	t.Helper()
	shim := t.TempDir()
	root := t.TempDir()
	script := `#!/bin/sh
case "${STATERIPPLE_FAKE_GO_MODE:-}" in
ok)
	printf 'stdout bytes\n'
	printf 'noise\n' >&2
	exit 0
	;;
fail)
	printf '{"ImportPath":"example.com/m/a"}\n'
	printf '%s\n' "${STATERIPPLE_FAKE_GO_ROOT:-}" >&2
	exit 7
	;;
sleep)
	printf '{"ImportPath":"example.com/m/a"}\n'
	if [ -n "${STATERIPPLE_FAKE_GO_READY:-}" ]; then : > "$STATERIPPLE_FAKE_GO_READY"; fi
	sleep 30
	;;
flood)
	dd if=/dev/zero bs=65536 count=1200 2>/dev/null
	exit 0
	;;
esac
exit 0
`
	writeFile(t, shim, "go", script)
	if err := os.Chmod(filepath.Join(shim, "go"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STATERIPPLE_FAKE_GO_MODE", mode)
	t.Setenv("STATERIPPLE_FAKE_GO_ROOT", root)
	return root
}

func TestGoCommandTimeoutConstant(t *testing.T) {
	if goCommandTimeout != 300*time.Second {
		t.Fatalf("goCommandTimeout=%s, want 300s", goCommandTimeout)
	}
}

// A short per-command deadline injected explicitly through
// goCommandWithTimeout must interrupt a stalling go invocation, report
// the interruption as a fatal execution error carrying the deadline
// identity, and return no stdout even though the child already wrote a
// complete JSON object before stalling.
func TestGoCommandInjectedDeadlineInterruptsFatally(t *testing.T) {
	root := fakeGo(t, "sleep")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	data, err := goCommandWithTimeout(ctx, root, 300*time.Millisecond, "env", "-json", "GOVERSION")
	elapsed := time.Since(start)
	var fatal *goExecutionError
	if err == nil || len(data) != 0 || !errors.As(err, &fatal) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline interruption: data=%q err=%v", data, err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("deadline not enforced promptly: %s", elapsed)
	}
}

// A parent deadline earlier than the production per-command deadline must
// win.
func TestGoCommandParentDeadlineWins(t *testing.T) {
	root := fakeGo(t, "sleep")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	data, err := goCommandWithTimeout(ctx, root, goCommandTimeout, "env", "-json", "GOVERSION")
	elapsed := time.Since(start)
	var fatal *goExecutionError
	if err == nil || len(data) != 0 || !errors.As(err, &fatal) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parent deadline: data=%q err=%v", data, err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("parent deadline not honored: %s", elapsed)
	}
}

// Cancelling the parent context must interrupt the running child promptly,
// report cancellation as a fatal execution error with the context.Canceled
// identity, and return no stdout despite the complete JSON already written.
func TestGoCommandParentCancellationInterruptsFatally(t *testing.T) {
	root := fakeGo(t, "sleep")
	ready := filepath.Join(t.TempDir(), "go-ready")
	t.Setenv("STATERIPPLE_FAKE_GO_READY", ready)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := goCommandWithTimeout(ctx, root, goCommandTimeout, "env", "-json", "GOVERSION")
		done <- result{data, err}
	}()
	until := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(until) {
			t.Fatal("fixture setup: fake go never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	res := <-done
	var fatal *goExecutionError
	if res.err == nil || len(res.data) != 0 || !errors.As(res.err, &fatal) || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("cancellation: data=%q err=%v", res.data, res.err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("cancellation not prompt: %s", time.Since(start))
	}
}

func TestGoCommandSuccessStreamsUnchanged(t *testing.T) {
	root := fakeGo(t, "ok")
	data, err := command(context.Background(), root, "go", "env", "-json", "GOVERSION")
	if err != nil || string(data) != "stdout bytes\n" {
		t.Fatalf("success: data=%q err=%v", data, err)
	}
}

// An ordinary nonzero go exit is not fatal: partial stdout stays usable and
// the error keeps its exit-status identity with root-redacted stderr.
func TestGoCommandOrdinaryFailureKeepsDataAndIdentity(t *testing.T) {
	root := fakeGo(t, "fail")
	data, err := command(context.Background(), root, "go", "env", "-json", "GOVERSION")
	var exitErr *exec.ExitError
	var fatal *goExecutionError
	if err == nil || string(data) != "{\"ImportPath\":\"example.com/m/a\"}\n" {
		t.Fatalf("ordinary failure data: %q err=%v", data, err)
	}
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("ordinary failure exit identity: %v", err)
	}
	if errors.As(err, &fatal) {
		t.Fatalf("ordinary failure classified fatal: %v", err)
	}
	if !strings.Contains(err.Error(), "<root>") || strings.Contains(err.Error(), root) {
		t.Fatalf("stderr not redacted: %v", err)
	}
}

// Exceeding a stream limit is fatal even though the child itself exits
// cleanly and the failure would otherwise look ordinary.
func TestGoCommandOutputLimitExceededIsFatal(t *testing.T) {
	root := fakeGo(t, "flood")
	data, err := command(context.Background(), root, "go", "env", "-json", "GOVERSION")
	var fatal *goExecutionError
	if err == nil || len(data) != 0 || !errors.As(err, &fatal) {
		t.Fatalf("output limit: data=%d bytes err=%v", len(data), err)
	}
	if !strings.Contains(err.Error(), "go output limit exceeded") {
		t.Fatalf("limit diagnostic: %v", err)
	}
}

// fakeGitFlood installs a shim `git` ahead of PATH that floods stdout past
// the 64 MiB stream limit and then keeps running. The write total is
// finite, the shim ignores SIGPIPE (modeling a child that survives the
// copier stopping at the limit), and everything runs as shell builtins in
// the shim process itself, so the directly owned command is the sole pipe
// writer: stopping it alone releases the pipes. It returns the command
// root.
func fakeGitFlood(t *testing.T) string {
	t.Helper()
	shim := t.TempDir()
	root := t.TempDir()
	script := `#!/bin/sh
trap '' PIPE
# 80-byte line, assembled into an ~80 KiB chunk, then printed a bounded
# number of times: 1100 * 83200 = ~87 MiB, past the 64 MiB stream limit.
line=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
chunk=
i=0
while [ "$i" -lt 1040 ]; do
	chunk="$chunk$line"
	i=$((i+1))
done
i=0
while [ "$i" -lt 1100 ]; do
	printf '%s' "$chunk"
	i=$((i+1))
done
# After the bounded flood, keep running (no child processes) so only the
# owned command holds the output pipes.
while :; do :; done
`
	writeFile(t, shim, "git", script)
	if err := os.Chmod(filepath.Join(shim, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	return root
}

// A Git child blocked writing after the stream limit is crossed must be
// rejected promptly at the limit — before the parent deadline — by stopping
// the directly owned command, with no usable data and without cancelling
// the caller's context.
func TestGitOutputLimitRejectsPromptlyWithoutHanging(t *testing.T) {
	root := fakeGitFlood(t)
	const parentDeadline = 30 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), parentDeadline)
	defer cancel()
	start := time.Now()
	data, err := command(ctx, root, "git", "rev-parse", "HEAD")
	elapsed := time.Since(start)
	if err == nil || len(data) != 0 {
		t.Fatalf("git flood: data=%d bytes err=%v", len(data), err)
	}
	if !strings.Contains(err.Error(), "git output limit exceeded") {
		t.Fatalf("git limit diagnostic: %v", err)
	}
	if elapsed >= parentDeadline {
		t.Fatalf("git flood not rejected before parent deadline: %s", elapsed)
	}
	select {
	case <-ctx.Done():
		t.Fatalf("caller context cancelled by limit handling: %v", ctx.Err())
	default:
	}
}
