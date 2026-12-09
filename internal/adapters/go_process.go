package adapters

import "time"

const goWaitDelay = 2 * time.Second

type goExecutionError struct{ err error }

func (e *goExecutionError) Error() string { return "Go execution failed: " + e.err.Error() }
func (e *goExecutionError) Unwrap() error { return e.err }
