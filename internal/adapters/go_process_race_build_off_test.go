//go:build ((darwin && !ios) || (linux && !android)) && !race

package adapters

// raceTestBuild is false outside race builds; see raceTestBuild in
// go_process_race_build_on_test.go.
const raceTestBuild = false
