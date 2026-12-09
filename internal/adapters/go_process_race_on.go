//go:build ((darwin && !ios) || (linux && !android)) && race

package adapters

import (
	"io"
	"os"
)

// supStderrDest is the supervisor's stderr destination (F03-IR-07). In race
// builds the supervisor inherits the parent's stderr: its GORACE reports
// must stay visible for evidence collection, and the GORACE merge keeps
// caller options like log_path and halt_on_error effective. Normal builds
// (go_process_race_off.go) keep discarding: stray output must never leak
// into user terminals.
var supStderrDest io.Writer = os.Stderr
