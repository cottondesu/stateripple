package adapters

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeGoToolchain installs a shim `go` ahead of PATH that answers the four
// goGraph invocations: `go env -json`, the build-context `go list -f`, and
// `go list -m -json` succeed, while the final `go list -e` emits one valid
// package JSON object and then follows mode: "sleep" touches
// STATERIPPLE_FAKE_GO_READY and stalls far longer than any deadline under
// test, "fail" exits 7 with the useful JSON already written.
func fakeGoToolchain(t *testing.T, mode string) {
	t.Helper()
	shim := t.TempDir()
	script := `#!/bin/sh
root=$(pwd -P)
case "$1" in
env)
	printf '{"CGO_ENABLED":"0","GOARCH":"arm64","GOEXPERIMENT":"","GOFLAGS":"","GOOS":"darwin","GOMOD":"%s/go.mod","GOVERSION":"go1.99.0"}\n' "$root"
	exit 0
	;;
list)
	case "$2" in
	-m)
		printf '{"Dir":"%s","Main":true,"Path":"example.com/m"}\n' "$root"
		exit 0
		;;
	-mod=readonly)
		printf '||\n'
		exit 0
		;;
	-e)
		if [ -n "${STATERIPPLE_FAKE_GO_READY:-}" ]; then : > "$STATERIPPLE_FAKE_GO_READY"; fi
		printf '{"Dir":"%s/a","GoFiles":["a.go"],"ImportPath":"example.com/m/a","Module":{"Dir":"%s","Main":true,"Path":"example.com/m"},"Name":"a"}\n' "$root" "$root"
		case "${STATERIPPLE_FAKE_LIST_MODE:-}" in
		sleep) sleep 30 ;;
		fail) exit 7 ;;
		esac
		exit 0
		;;
	esac
	;;
esac
exit 0
`
	writeFile(t, shim, "go", script)
	if err := os.Chmod(filepath.Join(shim, "go"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STATERIPPLE_FAKE_LIST_MODE", mode)
}

// A parent deadline that fires after the final go list has written a valid
// package object must yield a typed fatal error and no packages: never a
// graph parsed from output left partial by the interruption. The graph
// level needs no timeout injection: a short parent deadline reaches every
// command through the context, while each command keeps the production
// timeout.
func TestGoGraphDeadlineAfterPartialJSONIsFatal(t *testing.T) {
	fakeGoToolchain(t, "sleep")
	ready := filepath.Join(t.TempDir(), "list-ready")
	t.Setenv("STATERIPPLE_FAKE_GO_READY", ready)
	root := fixture(t, basicFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	meta := &Metadata{}
	start := time.Now()
	_, packages, err := goGraph(ctx, root, meta)
	elapsed := time.Since(start)
	if _, statErr := os.Stat(ready); statErr != nil {
		t.Fatalf("fixture setup: final go list never started: %v", statErr)
	}
	var fatal *goExecutionError
	if err == nil || packages != nil || !errors.As(err, &fatal) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted graph: packages=%d err=%v", len(packages), err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("deadline not enforced promptly: %s", elapsed)
	}
}

// Cancelling the parent mid-list must yield a typed fatal error carrying
// the context.Canceled identity and no packages.
func TestGoGraphParentCancellationAfterPartialJSONIsFatal(t *testing.T) {
	fakeGoToolchain(t, "sleep")
	ready := filepath.Join(t.TempDir(), "list-ready")
	t.Setenv("STATERIPPLE_FAKE_GO_READY", ready)
	root := fixture(t, basicFiles())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		packages []goPackage
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		_, packages, err := goGraph(ctx, root, &Metadata{})
		done <- outcome{packages, err}
	}()
	until := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(until) {
			t.Fatal("fixture setup: final go list never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	out := <-done
	var fatal *goExecutionError
	if out.err == nil || out.packages != nil || !errors.As(out.err, &fatal) || !errors.Is(out.err, context.Canceled) {
		t.Fatalf("cancelled graph: packages=%d err=%v", len(out.packages), out.err)
	}
}

// An ordinary nonzero exit of the final go list with useful package JSON
// keeps the existing degrade-to-incomplete semantics: a graph is built,
// the run warns, and no error is returned.
func TestGoGraphOrdinaryListFailureWithPackagesWarns(t *testing.T) {
	fakeGoToolchain(t, "fail")
	root := fixture(t, basicFiles())
	meta := &Metadata{}
	s, packages, err := goGraph(context.Background(), root, meta)
	if err != nil || len(packages) == 0 || !meta.Incomplete {
		t.Fatalf("ordinary failure: packages=%d err=%v incomplete=%v warnings=%v", len(packages), err, meta.Incomplete, meta.Warnings)
	}
	found := false
	for _, n := range s.Nodes {
		if n.ID == "pkg:example.com/m/a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("graph missing package node: %v", s.Nodes)
	}
}
