//go:build darwin || linux

// Shared fixtures for the NF-04 CLI binary integration tests: the disposable
// Git repository builder, the fake Go toolchain and child environment, the
// analyze runner and the diagnostic/canary assertions used by both the
// preflight and SIGTERM tests.

package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// nf04HostileFIFO names a Go candidate whose bytes would forge a diagnostic
// line, clear a terminal or reorder text when shown raw; nf04HostileEscaped
// is the exact escaped form the one-line diagnostic must carry.
const nf04HostileFIFO = "a\nstateripple: forged\r\x1b[2J\a\x7f\u0085\u009b\u2028\u2029\u202e\u2066\u200b\ufeff.go"
const nf04HostileEscaped = `a\nstateripple: forged\r\x1b[2J\a\x7f` + `\u0085` + `\u009b` + `\u2028` + `\u2029` + `\u202e` + `\u2066` + `\u200b` + `\ufeff` + `.go`

// nf04AnalyzeRepo builds a disposable clean single-module Git repository with
// two commits: every Git check passes, preflight walks a clean worktree, and
// the first Go command analyze runs is `go env`. Nothing here commits to the
// working checkout.
func nf04AnalyzeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	nf04Git(t, dir, "init", "--quiet")
	files := map[string]string{
		".gitignore":    "ignored/\n",
		"go.mod":        "module example.test/cli\n\ngo 1.23\n",
		"value.go":      "package cli\nconst Value = 1\n",
		"value_test.go": "package cli\nimport \"testing\"\nfunc TestValue(t *testing.T) { if Value < 1 { t.Fatal(Value) } }\n",
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	nf04Git(t, dir, "add", ".")
	nf04Git(t, dir, "commit", "--quiet", "-m", "baseline")
	if err := os.WriteFile(filepath.Join(dir, "value.go"), []byte("package cli\nconst Value = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nf04Git(t, dir, "add", ".")
	nf04Git(t, dir, "commit", "--quiet", "-m", "source change")
	return dir
}

// nf04Git runs git in dir and fails the test on any error.
func nf04Git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := nf04GitRun(t, dir, args...); err != nil {
		t.Fatal(err)
	}
}

// nf04GitOut runs git in dir and returns its standard output.
func nf04GitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := nf04GitRun(t, dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func nf04GitRun(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = childEnv("GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=StateRipple NF04 Test", "GIT_AUTHOR_EMAIL=nf04@example.invalid", "GIT_COMMITTER_NAME=StateRipple NF04 Test", "GIT_COMMITTER_EMAIL=nf04@example.invalid")
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %v: %w\n%s", args, err, errBuf.String())
	}
	return out.String(), nil
}

// nf04FakeGo installs a fake go executable that records every invocation
// into canary and then fails. Preflight must reject the worktree before any
// Go command, so the canary must stay absent.
func nf04FakeGo(t *testing.T) (binDir, canary string) {
	t.Helper()
	binDir = t.TempDir()
	canary = filepath.Join(binDir, "go-invoked")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexit 1\n", canary)
	if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir, canary
}

// nf04ChildEnvWithBinDir returns the child environment without the Go policy
// variables analyze rejects and with binDir prepended to PATH exactly once.
func nf04ChildEnvWithBinDir(binDir string) []string {
	env := []string{}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "GOFLAGS", "GOEXPERIMENT", "GOWORK", "PATH":
		default:
			env = append(env, v)
		}
	}
	return append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// nf04RunAnalyze executes the built binary's analyze under a finite watchdog
// and reports its exit status and captured streams.
func nf04RunAnalyze(t *testing.T, bin, root, binDir, out string) (code int, stdout, stderr string, timedOut bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "analyze", "--format", "json", "--out", out)
	cmd.Dir = root
	cmd.Env = nf04ChildEnvWithBinDir(binDir)
	// Dedicated group for the CLI, so its fixture processes never share
	// this test process's group. No group signal or cleanup is done here.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	err := cmd.Run()
	timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("execute analyze: %v\n%s", err, errBuf.String())
		}
		code = exit.ExitCode()
	}
	return code, outBuf.String(), errBuf.String(), timedOut
}

// nf04RequireOneEscapedLine fails unless stderr is exactly one valid line of
// graphic runes, and returns that line.
func nf04RequireOneEscapedLine(t *testing.T, stderr string) string {
	t.Helper()
	body, terminated := strings.CutSuffix(stderr, "\n")
	if !terminated || strings.Contains(body, "\n") || !utf8.ValidString(body) {
		t.Fatalf("diagnostic is not one valid line: %q", stderr)
	}
	for _, r := range body {
		if !strconv.IsGraphic(r) {
			t.Fatalf("diagnostic contains raw %U: %q", r, stderr)
		}
	}
	return body
}

// nf04RequireCanaryUntouched proves no Go command was invoked.
func nf04RequireCanaryUntouched(t *testing.T, canary string) {
	t.Helper()
	data, err := os.ReadFile(canary)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("fake go was invoked before preflight rejected the worktree: %q", data)
}
