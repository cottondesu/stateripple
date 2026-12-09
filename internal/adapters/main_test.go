package adapters

import (
	"os"
	"testing"
)

// inheritedGoPolicy lists the variables that Analyze itself inspects in its own
// process and reports as unsupported. A developer's or CI runner's values must
// not decide test outcomes, so they are cleared once before any test starts.
// Tests that exercise these variables set them explicitly with t.Setenv.
var inheritedGoPolicy = []string{"GOFLAGS", "GOEXPERIMENT", "GOWORK"}

func TestMain(m *testing.M) {
	// Private supervisor role dispatch comes first: the supervisor child
	// never runs tests and never observes the environment normalization
	// below.
	if HasSupervisorRole() {
		os.Exit(RunSupervisorRole())
	}
	for _, key := range inheritedGoPolicy {
		os.Unsetenv(key)
	}
	os.Exit(m.Run())
}
