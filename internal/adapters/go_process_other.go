//go:build (!darwin && !linux) || ios || android

package adapters

import (
	"context"
	"errors"
	"os/exec"
)

func newGoProcess(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.WaitDelay = goWaitDelay
	return cmd
}

// RunSupervisorRole fails closed on platforms without the private supervisor:
// a role marker can only originate from a unix parent, so its presence here
// is treated as an unsupported invocation.
func RunSupervisorRole() int {
	return 126
}

func runGoProcess(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Run()
	if ctx.Err() != nil {
		return &goExecutionError{errors.Join(ctx.Err(), err)}
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return &goExecutionError{err}
	}
	return err
}
