package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/cottondesu/stateripple/internal/adapters"
	"github.com/cottondesu/stateripple/internal/cli"
)

func main() {
	// Private supervisor role dispatch: must precede every other main
	// behavior. Invalid role activation fails closed inside the role and
	// never falls through to the CLI.
	if adapters.HasSupervisorRole() {
		os.Exit(adapters.RunSupervisorRole())
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(code)
}
