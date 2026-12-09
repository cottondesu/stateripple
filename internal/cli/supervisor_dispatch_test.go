package cli_test

import (
	"os"
	"testing"

	"github.com/cottondesu/stateripple/internal/adapters"
)

// TestMain routes the private supervisor role before any test machinery
// runs. In-process cli.Run callers (the NF-04 regressions) spawn this test
// binary itself as the supervisor; without the dispatch the child would run
// the whole CLI test suite with the stat pipe as stdout.
func TestMain(m *testing.M) {
	if adapters.HasSupervisorRole() {
		os.Exit(adapters.RunSupervisorRole())
	}
	os.Exit(m.Run())
}
