//go:build darwin || linux

// NF-04 CLI binary integration tests: analyze preflight must reject an
// ignored .go FIFO from worktree metadata alone, before any Go command runs,
// without touching outputs or the Git repository. These tests build the real
// binary, work only in disposable roots, and never read from a FIFO.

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

func TestNF04AnalyzeRejectsIgnoredGoFIFOPreflight(t *testing.T) {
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
			fifo := filepath.Join(fifoDir, "pipe.go")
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
				t.Fatalf("analyze blocked on the ignored FIFO")
			}
			want := "stateripple: preflight Go file \"ignored/pipe.go\" is a FIFO\n"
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
			t.Logf("preflight rejected ignored/pipe.go before any Go command: code=1 stderr=%q", stderr)
		})
	}
}

func TestNF04AnalyzeMultipleFIFODiagnosticsDeterministic(t *testing.T) {
	bin := buildBinary(t)
	root := nf04AnalyzeRepo(t)
	fifoDir := filepath.Join(root, "ignored")
	if err := os.Mkdir(fifoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"aardvark.go", "zebra.go"} {
		if err := syscall.Mkfifo(filepath.Join(fifoDir, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binDir, canary := nf04FakeGo(t)
	out := filepath.Join(t.TempDir(), "report.json")
	want := "stateripple: preflight Go file \"ignored/aardvark.go\" is a FIFO\n"
	first := ""
	for run := 1; run <= 3; run++ {
		code, stdout, stderr, timedOut := nf04RunAnalyze(t, bin, root, binDir, out)
		if timedOut {
			t.Fatalf("run %d blocked on a FIFO", run)
		}
		if code != 1 || stdout != "" || stderr != want {
			t.Fatalf("run %d: code=%d stdout=%q stderr=%q want=%q", run, code, stdout, stderr, want)
		}
		if first == "" {
			first = stderr
		} else if stderr != first {
			t.Fatalf("run %d diagnostic differs: %q vs %q", run, stderr, first)
		}
	}
	nf04RequireCanaryUntouched(t, canary)
	if _, err := os.Lstat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("new --out destination created: %v", err)
	}
	t.Logf("three runs reported the lexically first FIFO identically: %q", first)
}

func TestNF04AnalyzeHostileFIFONameEscapesToOneLine(t *testing.T) {
	bin := buildBinary(t)
	root := nf04AnalyzeRepo(t)
	fifoDir := filepath.Join(root, "ignored")
	if err := os.Mkdir(fifoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{nf04HostileFIFO, "zebra.go"} {
		if err := syscall.Mkfifo(filepath.Join(fifoDir, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binDir, canary := nf04FakeGo(t)
	out := filepath.Join(t.TempDir(), "report.json")
	want := "stateripple: preflight Go file \"ignored/" + nf04HostileEscaped + "\" is a FIFO"
	first := ""
	for run := 1; run <= 2; run++ {
		code, stdout, stderr, timedOut := nf04RunAnalyze(t, bin, root, binDir, out)
		if timedOut {
			t.Fatalf("run %d blocked on the hostile FIFO", run)
		}
		if code != 1 || stdout != "" {
			t.Fatalf("run %d: code=%d stdout=%q stderr=%q", run, code, stdout, stderr)
		}
		body := nf04RequireOneEscapedLine(t, stderr)
		if body != want {
			t.Fatalf("run %d body=%q want=%q", run, body, want)
		}
		if first == "" {
			first = body
		} else if body != first {
			t.Fatalf("run %d diagnostic differs: %q vs %q", run, body, first)
		}
	}
	nf04RequireCanaryUntouched(t, canary)
	t.Logf("hostile FIFO name escaped to one deterministic line: %q", first)
}
