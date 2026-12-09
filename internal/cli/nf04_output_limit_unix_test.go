//go:build darwin || linux

// NF-04 CLI regression: when the final `go list` floods stdout or stderr
// past the 64 MiB stream limit, analyze must exit 1 with one escaped
// diagnostic line, publish no report, and leave an existing --out
// destination byte-for-byte intact. The fake toolchain answers every
// earlier invocation correctly and floods only the final collection with a
// bounded dd write (65 MiB, finite), so the overflow provably lands at the
// end of analysis and the limit — not a deadline or a broken child — stops
// the run.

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

// nf04LimitGoShim is the finite fake go toolchain. It resolves the real root
// with pwd -P so GOMOD keeps the true root module identity, answers `go env`,
// the build-context `go list` and `go list -m` for module example.test/cli,
// and for the final `go list -e` writes a bounded 65 MiB of zeros to the
// stream named by STATERIPPLE_NF04_LIMIT_STREAM, then exits 0.
const nf04LimitGoShim = `#!/bin/sh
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
		if [ "${STATERIPPLE_NF04_LIMIT_STREAM:-}" = stderr ]; then
			dd if=/dev/zero bs=1048576 count=65 >&2 2>/dev/null
		else
			dd if=/dev/zero bs=1048576 count=65 2>/dev/null
		fi
		exit 0
		;;
	esac
	;;
esac
exit 1
`

func TestNF04AnalyzeFinalListOutputLimitOverflow(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		stream   string
		existing bool
	}{
		{"stdout overflow, fresh output destination", "stdout", false},
		{"stderr overflow, fresh output destination", "stderr", false},
		{"stdout overflow, existing output destination", "stdout", true},
		{"stderr overflow, existing output destination", "stderr", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := nf04AnalyzeRepo(t)
			binDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(nf04LimitGoShim), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("STATERIPPLE_NF04_LIMIT_STREAM", scenario.stream)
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
			// Generous watchdog that must never fire: the limit, not a
			// deadline, has to stop the run.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := []string{"analyze", "--format", "json", "--out", out}
			var stdout, stderr bytes.Buffer
			start := time.Now()
			code := cli.Run(ctx, args, &stdout, &stderr)
			elapsed := time.Since(start)

			if code != 1 || stdout.Len() != 0 {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if elapsed >= 25*time.Second {
				t.Fatalf("limit handling not prompt: %v elapsed", elapsed)
			}
			body := nf04RequireOneEscapedLine(t, stderr.String())
			if !strings.Contains(body, "output limit exceeded") {
				t.Fatalf("missing output-limit diagnostic: %q", body)
			}
			if scenario.existing {
				got, err := os.ReadFile(out)
				if err != nil || !bytes.Equal(got, sentinel) {
					t.Fatalf("pre-existing --out changed: %q (%v)", got, err)
				}
			} else if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("new --out destination created: %v", err)
			}
			t.Logf("final go list %s overflow rejected: args=%v code=%d elapsed=%v stderr=%q", scenario.stream, args, code, elapsed, body)
		})
	}
}
