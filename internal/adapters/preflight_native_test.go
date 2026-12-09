package adapters

import (
	"context"
	"testing"
)

// TestPreflightNativeCandidateExtensions pins the exact case-sensitive
// candidate set verified against go/build's fileListForExt in both Go 1.26.1
// and Go 1.27.1, and the retained dot/underscore name exclusions.
func TestPreflightNativeCandidateExtensions(t *testing.T) {
	for _, name := range []string{
		"main.go",
		"a.c", "a.h",
		"a.cc", "a.cpp", "a.cxx",
		"a.hh", "a.hpp", "a.hxx",
		"a.m",
		"a.s", "a.S", "a.sx",
		"a.f", "a.F", "a.for", "a.f90",
		"a.swig", "a.swigcxx",
	} {
		if !preflightGoCandidate(name) {
			t.Errorf("preflightGoCandidate(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		// Upper-case spellings Go does not recognize are not candidates.
		"A.GO", "pipe.C", "pipe.H", "pipe.CC", "pipe.M", "pipe.FOR", "pipe.SWIG",
		// .syso stays outside this mitigation.
		"lib.syso",
		// Extensions Go does not recognize are not candidates.
		"pipe.gox", "notes.txt", "main.py", "a.f95", "a.java", "a.asm",
		"a.go.txt", "a.c.bak", "swig", "cxx",
		// Dot- and underscore-prefixed names stay excluded.
		".hidden.go", ".hidden.c", "_under.go", "_under.c", "._x.c",
	} {
		if preflightGoCandidate(name) {
			t.Errorf("preflightGoCandidate(%q) = true, want false", name)
		}
	}
}

// TestPreflightNativeRegularFilesAllowed walks a tree holding regular files
// for every recognized extension; regular native sources must pass.
func TestPreflightNativeRegularFilesAllowed(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/m\n\ngo 1.23\n")
	// Names differ beyond case so the fixture survives case-insensitive
	// filesystems.
	for _, name := range []string{
		"main.go",
		"native.c", "header.h",
		"native.cc", "native.cpp", "native.cxx",
		"native.hh", "native.hpp", "native.hxx",
		"objc.m",
		"asm.s", "asm_upper.S", "asm.sx",
		"ftn.f", "ftn_upper.F", "ftn.for", "ftn.f90",
		"native.swig", "native.swigcxx",
		"ignored/lib.syso", "notes.txt",
	} {
		writeFile(t, root, name, "int x;\n")
	}
	if err := preflightGoFiles(context.Background(), root, preflightEntryLimit); err != nil {
		t.Fatalf("regular native sources rejected: %v", err)
	}
}
