//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package adapters

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// makeFIFO creates a FIFO at path, creating parent directories as needed.
// Nothing ever opens it: opening a FIFO for reading blocks until a writer
// appears, so a test that finishes proves the FIFO was never opened.
func makeFIFO(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("fixture setup: %v", err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("fixture setup: mkfifo %s: %v", path, err)
	}
}

// preflightDeadline bounds one preflight walk so a fixture fault fails fast
// instead of hanging the test run.
func preflightDeadline(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestPreflightRejectsWithoutOpeningFIFO(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "a/keep.go", "package a\n")
	makeFIFO(t, filepath.Join(root, "a", "pipe.go"))
	err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if err == nil || !strings.Contains(err.Error(), "FIFO") ||
		!strings.Contains(err.Error(), `"a/pipe.go"`) {
		t.Fatalf("FIFO candidate must be rejected by name and type: %v", err)
	}
}

func TestPreflightFIFODiagnosticsDeterministic(t *testing.T) {
	root := t.TempDir()
	makeFIFO(t, filepath.Join(root, "m.go"))
	makeFIFO(t, filepath.Join(root, "a", "a.go"))
	makeFIFO(t, filepath.Join(root, "a", "z.go"))
	first := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	second := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if first == nil || second == nil {
		t.Fatalf("FIFO candidates accepted: %v %v", first, second)
	}
	if first.Error() != second.Error() {
		t.Fatalf("diagnostics differ between identical walks:\n%v\n%v", first, second)
	}
	if !strings.Contains(first.Error(), `"a/a.go"`) {
		t.Fatalf("first depth-first lexical FIFO must be named: %v", first)
	}
}

func TestPreflightRejectsSocket(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "pipe.go")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("fixture setup: %v", err)
	}
	t.Cleanup(func() {
		listener.Close()
		os.Remove(socket)
	})
	err = preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if err == nil || !strings.Contains(err.Error(), "socket") ||
		!strings.Contains(err.Error(), `"pipe.go"`) {
		t.Fatalf("socket candidate must be rejected by name and type: %v", err)
	}
}

func TestPreflightClassifiesModesWithoutDevices(t *testing.T) {
	// Device and unknown modes are exercised synthetically: creating real
	// device nodes needs privileges no test runner should have.
	for _, tc := range []struct {
		mode os.FileMode
		want string
	}{
		{0, "regular file"},
		{os.ModeDir, "directory"},
		{os.ModeSymlink, "symbolic link"},
		{os.ModeNamedPipe, "FIFO"},
		{os.ModeSocket, "socket"},
		{os.ModeDevice, "device"},
		{os.ModeDevice | os.ModeCharDevice, "device"},
		{os.ModeIrregular, "irregular file"},
		{os.ModeCharDevice, "unknown file type"}, // a type bit no plain lstat reports alone
	} {
		if got := preflightFileType(tc.mode); got != tc.want {
			t.Errorf("preflightFileType(%v) = %q, want %q", tc.mode, got, tc.want)
		}
	}
}

func TestPreflightSymlinkedCandidates(t *testing.T) {
	t.Run("regular target allowed", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "real.txt", "target\n")
		if err := os.Symlink("real.txt", filepath.Join(root, "link.go")); err != nil {
			t.Fatal(err)
		}
		if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
			t.Fatalf("symbolic link to a regular file rejected: %v", err)
		}
	})
	t.Run("dangling rejected", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink("gone", filepath.Join(root, "link.go")); err != nil {
			t.Fatal(err)
		}
		err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
		if err == nil || !strings.Contains(err.Error(), "symbolic link") ||
			!strings.Contains(err.Error(), `"link.go"`) {
			t.Fatalf("dangling candidate must be rejected by name and type: %v", err)
		}
	})
	t.Run("FIFO target rejected", func(t *testing.T) {
		root := t.TempDir()
		makeFIFO(t, filepath.Join(root, "fifo"))
		if err := os.Symlink("fifo", filepath.Join(root, "link.go")); err != nil {
			t.Fatal(err)
		}
		err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
		if err == nil || !strings.Contains(err.Error(), "FIFO") ||
			!strings.Contains(err.Error(), `"link.go"`) {
			t.Fatalf("symbolic link to a FIFO must be rejected: %v", err)
		}
	})
	t.Run("directory target skipped", func(t *testing.T) {
		root := t.TempDir()
		// The target lives under an excluded directory, so it is reachable
		// only through the symbolic link; recursing along the link would
		// find the FIFO.
		makeFIFO(t, filepath.Join(root, ".hidden", "target", "pipe.go"))
		if err := os.Symlink(filepath.Join(".hidden", "target"), filepath.Join(root, "link.go")); err != nil {
			t.Fatal(err)
		}
		if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
			t.Fatalf("directory symbolic link must be skipped without recursion: %v", err)
		}
	})
	t.Run("noncandidate dangling ignored", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink("gone", filepath.Join(root, "skip.txt")); err != nil {
			t.Fatal(err)
		}
		if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
			t.Fatalf("noncandidate symbolic link inspected: %v", err)
		}
	})
}

func TestPreflightSkipsExcludedDirectoriesAndNames(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "keep.go", "package main\n")
	for _, dir := range []string{".git", ".hidden", "_under", "testdata", "vendor"} {
		makeFIFO(t, filepath.Join(root, dir, "pipe.go"))
	}
	makeFIFO(t, filepath.Join(root, ".dot.go"))
	makeFIFO(t, filepath.Join(root, "_under.go"))
	if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
		t.Fatalf("excluded directories or names inspected: %v", err)
	}
}

func TestPreflightSkipsNestedModulesButNotGoModDirectories(t *testing.T) {
	t.Run("nested module contents skipped", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "keep.go", "package main\n")
		writeFile(t, root, "nested/go.mod", "module example.com/nested\n")
		makeFIFO(t, filepath.Join(root, "nested", "pipe.go"))
		if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
			t.Fatalf("nested module contents inspected: %v", err)
		}
	})
	t.Run("go.mod symbolic link to a directory traversed", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "keep.go", "package main\n")
		if err := os.MkdirAll(filepath.Join(root, "marker"), 0o755); err != nil {
			t.Fatal(err)
		}
		makeFIFO(t, filepath.Join(root, "nested", "pipe.go"))
		if err := os.Symlink(filepath.Join(root, "marker"), filepath.Join(root, "nested", "go.mod")); err != nil {
			t.Fatal(err)
		}
		// The link's own metadata must not decide the marker question: a
		// go.mod link to a directory marks nothing, so the nested tree is
		// walked and its FIFO candidate rejected, never opened.
		err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
		if err == nil || !strings.Contains(err.Error(), "FIFO") ||
			!strings.Contains(err.Error(), `"nested/pipe.go"`) {
			t.Fatalf("a go.mod symbolic link to a directory must not mark a module: %v", err)
		}
	})
	t.Run("go.mod symbolic link to a regular file skips module", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "keep.go", "package main\n")
		writeFile(t, root, "marker", "module example.com/nested\n")
		makeFIFO(t, filepath.Join(root, "nested", "pipe.go"))
		if err := os.Symlink(filepath.Join(root, "marker"), filepath.Join(root, "nested", "go.mod")); err != nil {
			t.Fatal(err)
		}
		// Resolving through the link must still recognize a regular marker,
		// so the nested module's contents stay skipped.
		if err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit); err != nil {
			t.Fatalf("a go.mod symbolic link to a regular file must mark the module: %v", err)
		}
	})
	t.Run("directory named go.mod traversed", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "keep.go", "package main\n")
		makeFIFO(t, filepath.Join(root, "sub", "go.mod", "pipe.go"))
		err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
		if err == nil || !strings.Contains(err.Error(), `"sub/go.mod/pipe.go"`) {
			t.Fatalf("a directory named go.mod must not mark a module: %v", err)
		}
	})
}

func TestPreflightRootExemptFromExclusions(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "vendor")
	writeFile(t, root, "go.mod", "module example.com/m\n")
	writeFile(t, root, "sub/ok.go", "package sub\n")
	makeFIFO(t, filepath.Join(root, "sub", "pipe.go"))
	err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if err == nil || !strings.Contains(err.Error(), `"sub/pipe.go"`) {
		t.Fatalf("root must be traversed despite its name and module marker: %v", err)
	}
}

func TestPreflightTraversesDotGoDirectory(t *testing.T) {
	root := t.TempDir()
	makeFIFO(t, filepath.Join(root, "pkg.go", "pipe.go"))
	err := preflightGoFiles(preflightDeadline(t), root, preflightEntryLimit)
	if err == nil || !strings.Contains(err.Error(), `"pkg.go/pipe.go"`) {
		t.Fatalf("directory ending in .go must remain traversable: %v", err)
	}
}

func TestAnalyzeRejectsIgnoredFIFOBeforeGoGraph(t *testing.T) {
	files := basicFiles()
	files[".gitignore"] = "gen/\n"
	root := fixture(t, files)
	makeFIFO(t, filepath.Join(root, "gen", "pipe.go"))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _, err := Analyze(ctx, root, "HEAD")
	if err == nil || !strings.Contains(err.Error(), `"gen/pipe.go"`) ||
		!strings.Contains(err.Error(), "FIFO") {
		t.Fatalf("ignored FIFO candidate must fail preflight before any Go tool runs: %v", err)
	}
}
