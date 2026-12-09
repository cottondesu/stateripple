//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package adapters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightNativeIgnoredCSourceFIFORejected proves an ignored .c FIFO is
// rejected from metadata alone. The makeFIFO contract proves it was never
// opened: the test finishing means nothing read from it.
func TestPreflightNativeIgnoredCSourceFIFORejected(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "a/keep.go", "package a\n")
	makeFIFO(t, filepath.Join(root, "ignored", "pipe.c"))
	err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if err == nil || !strings.Contains(err.Error(), "FIFO") ||
		!strings.Contains(err.Error(), `"ignored/pipe.c"`) {
		t.Fatalf("ignored .c FIFO candidate must be rejected by name and type: %v", err)
	}
}

func TestPreflightNativeSymlinkToFIFORejected(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "keep.go", "package main\n")
	makeFIFO(t, filepath.Join(root, "fifo"))
	if err := os.Symlink("fifo", filepath.Join(root, "link.c")); err != nil {
		t.Fatal(err)
	}
	err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if err == nil || !strings.Contains(err.Error(), "FIFO") ||
		!strings.Contains(err.Error(), `"link.c"`) {
		t.Fatalf("native candidate symbolic link to a FIFO must be rejected: %v", err)
	}
}

func TestPreflightNativeSkipsExcludedDirectoriesAndNames(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "keep.go", "package main\n")
	for _, dir := range []string{".git", ".hidden", "_under", "testdata", "vendor"} {
		makeFIFO(t, filepath.Join(root, dir, "pipe.c"))
	}
	makeFIFO(t, filepath.Join(root, ".dot.c"))
	makeFIFO(t, filepath.Join(root, "_under.c"))
	if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
		t.Fatalf("excluded directories or names inspected: %v", err)
	}
}

// TestPreflightNativeViolationDiagnosticsDeterministic pins the stable
// first-violation diagnostic across native candidate extensions.
func TestPreflightNativeViolationDiagnosticsDeterministic(t *testing.T) {
	root := t.TempDir()
	makeFIFO(t, filepath.Join(root, "m.c"))
	makeFIFO(t, filepath.Join(root, "a", "a.c"))
	makeFIFO(t, filepath.Join(root, "a", "z.hpp"))
	first := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	second := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if first == nil || second == nil {
		t.Fatalf("native FIFO candidates accepted: %v %v", first, second)
	}
	if first.Error() != second.Error() {
		t.Fatalf("diagnostics differ between identical walks:\n%v\n%v", first, second)
	}
	if !strings.Contains(first.Error(), `"a/a.c"`) {
		t.Fatalf("first depth-first lexical native FIFO must be named: %v", first)
	}
}

// TestPreflightNativeSysoFIFOUnchanged pins .syso's existing non-candidate
// treatment: this mitigation must not start inspecting it.
func TestPreflightNativeSysoFIFOUnchanged(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "keep.go", "package main\n")
	makeFIFO(t, filepath.Join(root, "ignored", "lib.syso"))
	if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
		t.Fatalf(".syso must keep its existing non-candidate treatment: %v", err)
	}
}

// TestPreflightNativeUnrecognizedFIFOIgnored proves upper-case and
// unrecognized extensions do not become candidates: no guessed case variants.
func TestPreflightNativeUnrecognizedFIFOIgnored(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "keep.go", "package main\n")
	makeFIFO(t, filepath.Join(root, "ignored", "pipe.C"))
	makeFIFO(t, filepath.Join(root, "ignored", "notes.txt"))
	if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
		t.Fatalf("unrecognized extensions must not become candidates: %v", err)
	}
}
