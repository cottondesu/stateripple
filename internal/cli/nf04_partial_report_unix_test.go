//go:build darwin || linux

// NF-04 CLI regression: when a parent deadline interrupts analyze's final
// `go list` right after it emitted one valid main-module package JSON object,
// no partial report may be published. Run is exercised in-process through
// cli.Run with a one-second parent deadline; the fake go toolchain answers
// every earlier invocation correctly, so the deadline provably lands during
// final collection. The shim execs a four-second sleep so a broken feature
// self-terminates; the test signals nothing and production must stop its own
// go process group.

package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cottondesu/stateripple/internal/cli"
)

// nf04PartialGoShim is the finite fake go toolchain. It resolves the real
// root with pwd -P so GOMOD keeps the true root module identity, answers
// `go env`, the build-context `go list` and `go list -m` for module
// example.test/cli, and for the final `go list -e` writes one valid
// main-module package JSON object, records its PID to
// $STATERIPPLE_NF04_LIST_READY and execs a four-second sleep.
const nf04PartialGoShim = `#!/bin/sh
root=$(pwd -P)
case "$1" in
env)
	printf '{"CGO_ENABLED":"0","GOARCH":"arm64","GOEXPERIMENT":"","GOFLAGS":"","GOOS":"darwin","GOMOD":"%s/go.mod","GOVERSION":"go1.99.0"}\n' "$root"
	exit 0
	;;
list)
	case "$2" in
	-m)
		printf '{"Dir":"%s","Main":true,"Path":"example.test/cli"}\n' "$root"
		exit 0
		;;
	-mod=readonly)
		printf '||\n'
		exit 0
		;;
	-e)
		printf '{"Dir":"%s","GoFiles":["value.go"],"ImportPath":"example.test/cli","Module":{"Dir":"%s","Main":true,"Path":"example.test/cli"},"Name":"cli","TestGoFiles":["value_test.go"]}\n' "$root" "$root"
		printf '%s\n' "$$" > "$STATERIPPLE_NF04_LIST_READY"
		exec sleep 4
		;;
	esac
	;;
esac
exit 1
`

func TestNF04AnalyzeParentDeadlineAfterPartialJSON(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		existing bool
	}{{"fresh output destination", false}, {"existing output destination", true}} {
		t.Run(scenario.name, func(t *testing.T) {
			root := nf04AnalyzeRepo(t)
			binDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(nf04PartialGoShim), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			ready := filepath.Join(binDir, "list-ready")
			t.Setenv("STATERIPPLE_NF04_LIST_READY", ready)
			out := filepath.Join(t.TempDir(), "report.json")
			sentinel := []byte("existing report\n")
			if scenario.existing {
				if err := os.WriteFile(out, sentinel, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// cwd is process-wide: no t.Parallel, and restore before cleanup.
			wd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(root); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.Chdir(wd); err != nil {
					t.Errorf("restore cwd: %v", err)
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			args := []string{"analyze", "--format", "json", "--out", out}
			var stdout, stderr bytes.Buffer
			start := time.Now()
			code := cli.Run(ctx, args, &stdout, &stderr)
			elapsed := time.Since(start)

			// The deadline must interrupt the final collection, not an
			// earlier step: the ready canary proves the final go list
			// already wrote its one valid package JSON object.
			goPID := nf04AwaitReadyPID(t, ready, time.Second)
			if code != 1 || stdout.Len() != 0 {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			body := nf04RequireOneEscapedLine(t, stderr.String())
			if !strings.Contains(body, "deadline exceeded") {
				t.Fatalf("missing deadline-exceeded diagnostic: %q", body)
			}
			if elapsed >= 3*time.Second {
				t.Fatalf("deadline not enforced promptly: %v elapsed", elapsed)
			}
			if scenario.existing {
				got, err := os.ReadFile(out)
				if err != nil || !bytes.Equal(got, sentinel) {
					t.Fatalf("pre-existing --out changed: %q (%v)", got, err)
				}
			} else if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("new --out destination created: %v", err)
			}
			// Keep the entire observation below the four-second self-expiry.
			budget := 3*time.Second - time.Since(start)
			if budget <= 0 {
				t.Fatal("no time remains to verify prompt child termination")
			}
			if budget > time.Second {
				budget = time.Second
			}
			nf04RequireGoChildStopped(t, goPID, budget)
			t.Logf("deadline interrupted partial JSON collection: args=%v pid=%d code=%d elapsed=%v stderr=%q", args, goPID, code, elapsed, body)
		})
	}
}
