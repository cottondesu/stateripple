//go:build ((darwin && !ios) || (linux && !android)) && race

package adapters

// raceTestBuild mirrors the outer build mode. The overlaid supervisor that
// buildOverlaidSupervisor compiles during a race run is built with the race
// detector too, exactly like the test binary that drives it: the supervisor
// gets the same instrumentation, and the nested build reuses the race objects
// the outer build already produced.
const raceTestBuild = true
