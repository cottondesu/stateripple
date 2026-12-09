package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const commandLimit = 64 << 20

// goCommandTimeout bounds every Go toolchain invocation so a wedged go
// command cannot stall analysis indefinitely. An earlier parent deadline
// still wins: the derived context cannot outlive its parent.
const goCommandTimeout = 300 * time.Second

type limitedBuffer struct {
	bytes.Buffer
	exceeded bool
	// onLimit, when set, runs once as the limit is crossed, on the copying
	// goroutine, before Write refuses the bytes.
	onLimit func()
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > commandLimit {
		b.exceeded = true
		if b.onLimit != nil {
			b.onLimit()
		}
		return 0, fmt.Errorf("command output exceeds %d bytes", commandLimit)
	}
	return b.Buffer.Write(p)
}

// ReadFrom hides bytes.Buffer's promoted ReadFrom, which would append to the
// buffer directly and bypass the limit in Write: exec's copying goroutine
// uses io.Copy, which prefers a destination's ReadFrom. Reading in bounded
// chunks keeps every byte subject to the limit.
func (b *limitedBuffer) ReadFrom(r io.Reader) (int64, error) {
	var total int64
	chunk := make([]byte, 32*1024)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			w, writeErr := b.Write(chunk[:n])
			total += int64(w)
			if writeErr != nil {
				return total, writeErr
			}
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

func command(ctx context.Context, root string, name string, args ...string) ([]byte, error) {
	if name == "go" {
		return goCommand(ctx, root, args...)
	}
	if name == "git" {
		args = append([]string{"--no-lazy-fetch"}, args...)
	}
	// Once a stream limit refuses a write, exec's copier abandons the pipe
	// and a child blocked writing would stall Run until the caller's
	// deadline. Cancelling a derived context stops only this directly owned
	// command — no timeout or process-group policy is added, and the
	// caller's context is never cancelled.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out, stderr limitedBuffer
	out.onLimit = cancel
	stderr.onLimit = cancel
	cmd := exec.CommandContext(runCtx, name, args...)
	cmd.Dir = root
	if name == "git" {
		cmd.Env = gitOfflineEnvironment()
	}
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	if out.exceeded || stderr.exceeded {
		return nil, fmt.Errorf("%s output limit exceeded", name)
	}
	if err != nil {
		return out.Bytes(), fmt.Errorf("%s: %w", name, &commandFailure{err, strings.ReplaceAll(strings.TrimSpace(stderr.String()), root, "<root>")})
	}
	return out.Bytes(), nil
}

// goCommand runs one Go toolchain invocation under the production
// per-command deadline.
func goCommand(ctx context.Context, root string, args ...string) ([]byte, error) {
	return goCommandWithTimeout(ctx, root, goCommandTimeout, args...)
}

// goCommandWithTimeout runs one Go toolchain invocation through the process
// lifecycle helpers under an explicit per-command deadline, so tests inject a
// short duration directly instead of mutating global state. An earlier parent
// deadline still wins. Fatal execution failures and context interruptions
// return no stdout: partial output is not usable after the child may have
// been killed mid-write.
func goCommandWithTimeout(ctx context.Context, root string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := newGoProcess(ctx, args...)
	cmd.Dir = root
	cmd.Env = offlineEnvironment()
	var out, stderr limitedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := runGoProcess(ctx, cmd)
	if out.exceeded || stderr.exceeded {
		// The limit diagnostic must not hide a coincident run failure or a
		// cancellation/deadline identity behind it.
		return nil, &goExecutionError{errors.Join(err, ctx.Err(), fmt.Errorf("go output limit exceeded"))}
	}
	if err == nil {
		return out.Bytes(), nil
	}
	var fatal *goExecutionError
	if errors.As(err, &fatal) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("go: %w", &commandFailure{err, strings.ReplaceAll(strings.TrimSpace(stderr.String()), root, "<root>")})
	}
	return out.Bytes(), fmt.Errorf("go: %w", &commandFailure{err, strings.ReplaceAll(strings.TrimSpace(stderr.String()), root, "<root>")})
}

type commandFailure struct {
	err        error
	diagnostic string
}

func (e *commandFailure) Error() string { return fmt.Sprintf("%v: %s", e.err, e.diagnostic) }
func (e *commandFailure) Unwrap() error { return e.err }

func gitOfflineEnvironment() []string {
	env := []string{}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		if key != "GIT_NO_LAZY_FETCH" && key != "GIT_TERMINAL_PROMPT" && key != "GIT_OPTIONAL_LOCKS" && !strings.HasPrefix(key, "GIT_TRACE") {
			env = append(env, v)
		}
	}
	return append(env, "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

func offlineEnvironment() []string {
	env := []string{}
	for _, v := range gitOfflineEnvironment() {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "GOWORK", "GOTOOLCHAIN", "GOPROXY", "GONOPROXY", "GOPRIVATE", "GOVCS", "GOSUMDB", "GONOSUMDB", "GOINSECURE", "GOENV", "GOFLAGS", "GOEXPERIMENT", "GO111MODULE":
		default:
			env = append(env, v)
		}
	}
	return append(env, "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none", "GOPRIVATE=", "GOVCS=*:off", "GOSUMDB=off", "GONOSUMDB=none", "GOINSECURE=", "GOENV=off", "GOFLAGS=", "GOEXPERIMENT=", "GO111MODULE=on")
}
