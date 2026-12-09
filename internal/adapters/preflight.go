package adapters

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// preflightEntryLimit bounds how many worktree entries one preflight walk
// may encounter before the walk is rejected; it bounds encountered entries
// only, not wall-clock time or memory beyond one directory listing.
const preflightEntryLimit = 250000

// preflightGoFiles rejects, before any Go tool invocation, every Go
// candidate file below root whose metadata — after resolving a symbolic
// link through one Stat — is not a regular file. Only directory-entry and
// stat metadata observed during the walk is inspected: candidate contents
// are never opened or read, symbolic links to directories are skipped, and
// no Go command runs. This describes the tree only as encountered; it
// cannot rule out a path being replaced with a special file after its
// metadata passed, and its work is bounded only by the encountered-entry
// limit.
//
// The walk is depth-first in lexical order and reports only the first
// problem. Every directory entry encountered below root counts against
// limit, including entries of excluded directories, but not their skipped
// children and not the root itself: exactly limit entries are allowed and
// the limit+1-st entry is rejected. The root is exempt from the directory
// name and nested-module exclusions that apply below it.
func preflightGoFiles(ctx context.Context, root string, limit int) error {
	seen := 0
	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("preflight Go files: %w", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("inspect worktree directory %q: %w", rel, err)
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("preflight Go files: %w", err)
			}
			name := entry.Name()
			entryRel := path.Join(rel, name)
			seen++
			if seen > limit {
				return fmt.Errorf("preflight entry limit %d exceeded at %q", limit, entryRel)
			}
			// A candidate that cannot be statted cannot be verified safe,
			// including one that vanished mid-walk: fail closed.
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("inspect worktree entry %q: %w", entryRel, err)
			}
			mode := info.Mode()
			switch {
			case mode.IsDir():
				if preflightExcludedDir(name) {
					continue
				}
				nested, err := preflightNestedModule(filepath.Join(dir, name), entryRel)
				if err != nil {
					return err
				}
				if nested {
					continue
				}
				if err := walk(filepath.Join(dir, name), entryRel); err != nil {
					return err
				}
			case mode&os.ModeSymlink != 0:
				if !preflightGoCandidate(name) {
					continue
				}
				target, err := os.Stat(filepath.Join(dir, name))
				if err != nil {
					return fmt.Errorf("preflight Go file %q is a symbolic link without a usable target: %w", entryRel, err)
				}
				if target.Mode().IsDir() {
					continue // directory symbolic links are skipped, never followed
				}
				if !target.Mode().IsRegular() {
					return fmt.Errorf("preflight Go file %q is a symbolic link to a %s", entryRel, preflightFileType(target.Mode()))
				}
			default:
				if !preflightGoCandidate(name) {
					continue
				}
				if !mode.IsRegular() {
					return fmt.Errorf("preflight Go file %q is a %s", entryRel, preflightFileType(mode))
				}
			}
		}
		return nil
	}
	if err := walk(root, "."); err != nil {
		return err
	}
	// A cancellation observed only after the walk finished must still fail
	// preflight: the tree was never fully verified.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("preflight Go files: %w", err)
	}
	return nil
}

// preflightGoCandidate reports whether name is a source candidate whose
// metadata preflight verifies: it ends in one of the recognized extensions
// and does not begin with a dot or underscore.
func preflightGoCandidate(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return false
	}
	switch path.Ext(name) {
	case ".go", ".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx",
		".m", ".s", ".S", ".sx", ".f", ".F", ".for", ".f90", ".swig", ".swigcxx":
		return true
	}
	return false
}

// preflightExcludedDir reports whether a directory named name must never be
// entered: Git internals, tool-ignored directories, and every dot- or
// underscore-prefixed directory.
func preflightExcludedDir(name string) bool {
	switch name {
	case ".git", "testdata", "vendor":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// preflightNestedModule reports whether dir holds its own go.mod marker and
// is therefore a nested Go module whose contents the root analysis must not
// walk. Like Go's own module detection, the marker is inspected with Stat:
// metadata of the target decides, so a go.mod symbolic link to a regular
// file is a marker while one to a directory is not. Only absence of the
// marker tolerates a stat failure; every other failure is rejected.
func preflightNestedModule(dir, rel string) (bool, error) {
	info, err := os.Stat(filepath.Join(dir, "go.mod"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect module marker %q: %w", path.Join(rel, "go.mod"), err)
	}
	return !info.IsDir(), nil
}

// preflightFileType names the file kind behind mode for diagnostics.
func preflightFileType(mode os.FileMode) string {
	switch {
	case mode.IsDir():
		return "directory"
	case mode&os.ModeSymlink != 0:
		return "symbolic link"
	case mode&os.ModeNamedPipe != 0:
		return "FIFO"
	case mode&os.ModeSocket != 0:
		return "socket"
	case mode&os.ModeDevice != 0:
		return "device"
	case mode&os.ModeIrregular != 0:
		return "irregular file"
	case mode.IsRegular():
		return "regular file"
	default:
		return "unknown file type"
	}
}
