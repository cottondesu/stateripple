//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// limitFakeGoScript is a finite shim: each mode writes an exact byte budget
// of zeros with dd — 1024 * 64 KiB = 64 MiB, optionally one extra byte — to
// stdout and/or stderr, then exits cleanly. Budgets are bounded, so the
// child never produces uncontrolled output and the owned process lifecycle
// stays responsible for cleanup.
const limitFakeGoScript = `#!/bin/sh
out=0
err=0
over=
under=
case "${STATERIPPLE_LIMIT_GO_MODE:-}" in
out-under)          out=1023; under=stdout ;;
out-exact)          out=1024 ;;
out-over)           out=1024; over=stdout ;;
err-under)          err=1023; under=stderr ;;
err-exact)          err=1024 ;;
err-over)           err=1024; over=stderr ;;
both-exact)         out=1024; err=1024 ;;
out-exact-err-over) out=1024; err=1024; over=stderr ;;
out-over-err-exact) out=1024; err=1024; over=stdout ;;
esac
[ "$out" -gt 0 ] && dd if=/dev/zero bs=65536 count="$out" 2>/dev/null
[ "$err" -gt 0 ] && dd if=/dev/zero bs=65536 count="$err" >&2 2>/dev/null
if [ "$under" = stdout ]; then dd if=/dev/zero bs=65535 count=1 2>/dev/null; fi
if [ "$under" = stderr ]; then dd if=/dev/zero bs=65535 count=1 >&2 2>/dev/null; fi
if [ "$over" = stdout ]; then printf 'x'; fi
if [ "$over" = stderr ]; then printf 'x' >&2; fi
exit 0
`

// Through the real goCommandWithTimeout process route, stdout and stderr
// must each accept exactly 64 MiB independently of each other and become
// fatal at one byte more, without cancelling the caller's context.
func TestGoCommandWithTimeoutStreamBoundaries(t *testing.T) {
	shim := t.TempDir()
	root := t.TempDir()
	writeFile(t, shim, "go", limitFakeGoScript)
	if err := os.Chmod(filepath.Join(shim, "go"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	cases := []struct {
		mode    string
		allowed bool
	}{
		{"out-under", true},
		{"out-exact", true},
		{"out-over", false},
		{"err-under", true},
		{"err-exact", true},
		{"err-over", false},
		{"both-exact", true},
		{"out-exact-err-over", false},
		{"out-over-err-exact", false},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("STATERIPPLE_LIMIT_GO_MODE", tc.mode)
			// Explicit finite watchdog for both the caller and the
			// per-command deadline; neither may be what stops an
			// over-limit stream.
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			data, err := goCommandWithTimeout(ctx, root, 60*time.Second, "env", "-json", "GOVERSION")
			if tc.allowed {
				wantLen := 0
				if tc.mode == "out-under" {
					wantLen = commandLimit - 1
				}
				if strings.Contains(tc.mode, "out-exact") || tc.mode == "both-exact" {
					wantLen = commandLimit
				}
				if err != nil || len(data) != wantLen {
					t.Fatalf("exact-limit run %s: data=%d err=%v", tc.mode, len(data), err)
				}
				return
			}
			var fatal *goExecutionError
			if err == nil || data != nil || !errors.As(err, &fatal) || !strings.Contains(err.Error(), "go output limit exceeded") {
				t.Fatalf("stream overflow %s not fatal: data=%d err=%v", tc.mode, len(data), err)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("caller context cancelled by limit handling: %v", ctx.Err())
			default:
			}
		})
	}
}
