//go:build ((darwin && !ios) || (linux && !android)) && !race

package adapters

import "io"

// supStderrDest is nil outside race builds (F03-IR-07): fd1 is the protocol
// stream and stray supervisor output must never leak into user terminals.
// Race builds (go_process_race_on.go) inherit stderr instead so GORACE
// reports stay visible.
var supStderrDest io.Writer
