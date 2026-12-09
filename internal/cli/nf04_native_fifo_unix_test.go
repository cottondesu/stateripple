//go:build darwin || linux

// F-02 CLI binary integration test: analyze preflight must reject an ignored
// .c FIFO from worktree metadata alone, before any Go command runs, with
// exit 1, no report, and untouched outputs. Mirrors the .go FIFO contract.

package cli_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestNF04AnalyzeRejectsIgnoredNativeFIFOPreflight(t *testing.T) {
	bin := buildBinary(t)
	for _, scenario := range []struct {
		name  string
		fresh bool
	}{{"fresh output destination", true}, {"existing output destination", false}} {
		t.Run(scenario.name, func(t *testing.T) {
			root := nf04AnalyzeRepo(t)
			fifoDir := filepath.Join(root, "ignored")
			if err := os.Mkdir(fifoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			fifo := filepath.Join(fifoDir, "pipe.c")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			binDir, canary := nf04FakeGo(t)
			out := filepath.Join(t.TempDir(), "report.json")
			sentinel := []byte("existing report\n")
			if !scenario.fresh {
				if err := os.WriteFile(out, sentinel, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			headBefore := nf04GitOut(t, root, "rev-parse", "HEAD")
			statusBefore := nf04GitOut(t, root, "status", "--porcelain=v1", "-z", "--untracked-files=all")

			code, stdout, stderr, timedOut := nf04RunAnalyze(t, bin, root, binDir, out)

			if timedOut {
				t.Fatalf("analyze blocked on the ignored native FIFO")
			}
			want := "stateripple: preflight Go file \"ignored/pipe.c\" is a FIFO\n"
			if code != 1 || stdout != "" || stderr != want {
				t.Fatalf("code=%d stdout=%q stderr=%q want=%q", code, stdout, stderr, want)
			}
			nf04RequireOneEscapedLine(t, stderr)
			nf04RequireCanaryUntouched(t, canary)
			if scenario.fresh {
				if _, err := os.Lstat(out); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("new --out destination created: %v", err)
				}
			} else {
				got, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, sentinel) {
					t.Fatalf("existing --out changed: %q", got)
				}
			}
			if after := nf04GitOut(t, root, "rev-parse", "HEAD"); after != headBefore {
				t.Fatalf("HEAD moved: before=%q after=%q", headBefore, after)
			}
			if after := nf04GitOut(t, root, "status", "--porcelain=v1", "-z", "--untracked-files=all"); after != statusBefore {
				t.Fatalf("index or worktree changed: before=%q after=%q", statusBefore, after)
			}
			info, err := os.Lstat(fifo)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode()&os.ModeNamedPipe == 0 || info.Mode().Perm() != 0o600 {
				t.Fatalf("FIFO identity not preserved: mode=%v", info.Mode())
			}
			t.Logf("preflight rejected ignored/pipe.c before any Go command: code=1 stderr=%q", stderr)
		})
	}
}
