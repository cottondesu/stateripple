package adapters

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreflightProductionEntryLimit(t *testing.T) {
	if preflightEntryLimit != 250000 {
		t.Fatalf("production preflight entry limit = %d, want 250000", preflightEntryLimit)
	}
}

func TestPreflightAcceptsRegularFiles(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/m\n\ngo 1.23\n")
	writeFile(t, root, "a/a.go", "package a\n")
	writeFile(t, root, "a/a_test.go", "package a\n")
	writeFile(t, root, "b/b.go", "package b\n")
	writeFile(t, root, "sub/deep/c.go", "package deep\n")
	// A directory ending in .go stays a traversable directory, and dot- or
	// underscore-prefixed file names are not candidates at all.
	writeFile(t, root, "dir.go/nested.go", "package dir\n")
	writeFile(t, root, ".hidden.go", "package hidden\n")
	writeFile(t, root, "_skipped.go", "package skipped\n")
	writeFile(t, root, "notes.txt", "notes\n")
	if err := preflightGoFiles(context.Background(), root, preflightEntryLimit); err != nil {
		t.Fatalf("worktree of regular files rejected: %v", err)
	}
}

func TestPreflightEntryLimitBoundary(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, ".git/config", "[core]\n")
	writeFile(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	writeFile(t, root, "a/a.go", "package a\n")
	writeFile(t, root, "a/b.go", "package a\n")
	writeFile(t, root, "go.mod", "module example.com/m\n")
	// Depth-first lexical encounter order: .git(1) a(2) a/a.go(3) a/b.go(4)
	// go.mod(5). The excluded .git entry itself counts; its two children
	// never do, which is why exactly five entries are seen.
	if err := preflightGoFiles(context.Background(), root, 5); err != nil {
		t.Fatalf("exactly limit entries must pass: %v", err)
	}
	if err := preflightGoFiles(context.Background(), root, 4); err == nil ||
		!strings.Contains(err.Error(), `preflight entry limit 4 exceeded at "go.mod"`) {
		t.Fatalf("entry limit+1 must reject the fifth entry: %v", err)
	}
	if err := preflightGoFiles(context.Background(), root, 2); err == nil ||
		!strings.Contains(err.Error(), `preflight entry limit 2 exceeded at "a/a.go"`) {
		t.Fatalf("deeper traversal must reject at the counted entry: %v", err)
	}
}

func TestPreflightContextCancelled(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "a/a.go", "package a\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := preflightGoFiles(ctx, root, preflightEntryLimit); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context must stop the walk: %v", err)
	}
}

// countdownContext wraps a Context and starts reporting cancellation from
// its Err method only after Err has returned nil calls times, so a test can
// cancel exactly at a known Err-check boundary without timing races. Done
// and Err flip together: the channel closes when Err first reports
// cancellation.
type countdownContext struct {
	parent    context.Context
	remaining int
	done      chan struct{}
	once      sync.Once
}

func newCountdownContext(parent context.Context, calls int) *countdownContext {
	return &countdownContext{parent: parent, remaining: calls, done: make(chan struct{})}
}

func (c *countdownContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *countdownContext) Done() <-chan struct{}       { return c.done }
func (c *countdownContext) Value(key any) any           { return c.parent.Value(key) }

func (c *countdownContext) Err() error {
	if err := c.parent.Err(); err != nil {
		return err
	}
	if c.remaining > 0 {
		c.remaining--
		return nil
	}
	c.once.Do(func() { close(c.done) })
	return context.Canceled
}

func TestPreflightCancelledAtWalkCompletion(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "keep.go", "package main\n")
	// With exactly one entry below root the walk performs three Err
	// checks: entering root, the single entry, and the post-walk
	// completion check. Cancelling at the third boundary must fail even
	// though traversal itself succeeded.
	ctx := newCountdownContext(context.Background(), 2)
	err := preflightGoFiles(ctx, root, preflightEntryLimit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation observed at walk completion must fail preflight: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "preflight Go files") {
		t.Fatalf("completion cancellation must use the wrapped preflight error: %v", err)
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("Err and Done must flip together on the countdown context")
	}
}

func TestAnalyzeKeepsNestedModuleWarning(t *testing.T) {
	files := basicFiles()
	files["nested/go.mod"] = "module example.com/nested\n\ngo 1.23\n"
	files["nested/n.go"] = "package nested\n"
	root := fixture(t, files)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, meta, err := Analyze(ctx, root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Incomplete {
		t.Fatalf("tracked nested go.mod must keep the analysis incomplete: %+v", meta)
	}
	found := false
	for _, warning := range meta.Warnings {
		if warning == "nested Go modules are unsupported: nested/go.mod" {
			found = true
		}
	}
	if !found {
		t.Fatalf("nested module warning lost: %v", meta.Warnings)
	}
}
