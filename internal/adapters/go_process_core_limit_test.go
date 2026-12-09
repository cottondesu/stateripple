//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"go/ast"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// F03-HR-03 regression coverage for the H-02 core-dump hardening.
//
// The independent review showed the previous tests could not fail for the
// hazards they claimed to cover: the darwin smoke test asserted the WORKER's
// directory (never the supervisor's cwd) without raising RLIMIT_CORE, and no
// test noticed when the RLIMIT_CORE=0 was moved to supervisor start, silently
// stripping the worker's dump budget (MH2b, undetected on both OS).
//
// This file adds the two assertions that are real on every supported OS and
// do not depend on the environment dumping cores at all:
//
//   - TestSupervisorMirrorCoreLimitStatic pins the mechanism in source: the
//     only RLIMIT_CORE write in product code is mirrorExit's Cur=0, applied
//     after the worker was reaped and BEFORE the disposition reset and the
//     self-kill (the timing that keeps the worker's own dump budget intact
//     while suppressing the supervisor's mirror dump);
//   - TestGoProcessWorkerCoreLimitNotInherited runs the real supervised
//     pipeline under a raised core limit and makes the isolated worker
//     fixture report its OWN current RLIMIT_CORE — a file-generation-free
//     proof that the supervisor did not clamp the worker's budget (MH2b is
//     detected on darwin and linux alike).
//
// What is deliberately NOT claimed here: actual core-file suppression on
// darwin (/cores, kern.corefile) and the macOS ReportCrash .ips artifacts are
// outside RLIMIT_CORE's reach and are recorded as NOT RUN in the evidence
// (F03-HR-04); pipe-mode core_pattern helpers on Linux are likewise NOT RUN.

// TestSupervisorMirrorCoreLimitStatic pins where, when and to what value
// the supervisor's RLIMIT_CORE is touched (F03-RR-03 / F03-HR-03 /
// F03-FM-07):
//
//	R-A  exactly one RLIMIT_CORE Setrlimit exists in product code, inside
//	     (*supSession).mirrorExit's signaled branch, and the value written
//	     is exactly Cur=0 (not Cur=Max — mutant N7 passed the previous
//	     location-only pin);
//	R-B  it executes lexically before resetSignalDefault(sig) and before the
//	     Kill(os.Getpid(), sig) self-termination it protects;
//	R-C  no other function reads or writes RLIMIT_CORE anywhere in the
//	     product (a budget change at supervisor start — the MH2b/N8 shape
//	     that the worker would inherit — fails here);
//	R-D  every check is import-alias aware: `sc "syscall"` does not evade
//	     the pins (mutant N8).
func TestSupervisorMirrorCoreLimitStatic(t *testing.T) {
	files := filterSupGuardFiles(parseSupGuardFiles(t, []string{"*.go"}), ".")
	if len(files) == 0 {
		t.Fatal("no package sources found")
	}
	syscallRoot := func(gf supGuardFile, root *ast.Ident) bool {
		path, imported := gf.imports[root.Name]
		return imported && (path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/"))
	}

	type site struct {
		file string
		fset *token.FileSet
		pos  token.Pos
		fn   string
	}
	var setSites, getSites []site
	var mirrorGF *supGuardFile
	var mirrorBody *ast.BlockStmt
	for _, gf := range files {
		file := gf.file
		fset := gf.fset
		path := gf.path
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
				continue
			}
			if se, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := se.X.(*ast.Ident); ok && id.Name == "supSession" && fd.Name.Name == "mirrorExit" {
					gfc := gf
					mirrorGF = &gfc
					mirrorBody = fd.Body
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Setrlimit" && sel.Sel.Name != "Getrlimit") {
				return true
			}
			root, ok := sel.X.(*ast.Ident)
			if !ok || !syscallRoot(gf, root) {
				return true
			}
			if len(call.Args) == 0 {
				return true
			}
			limit, ok := call.Args[0].(*ast.SelectorExpr)
			if !ok || limit.Sel == nil || limit.Sel.Name != "RLIMIT_CORE" {
				return true
			}
			// Enclosing function (best effort, by position).
			fn := "<package>"
			for _, decl := range file.Decls {
				if fdd, ok := decl.(*ast.FuncDecl); ok && fdd.Pos() <= call.Pos() && call.Pos() < fdd.End() {
					name := fdd.Name.Name
					if fdd.Recv != nil && len(fdd.Recv.List) == 1 {
						if se, ok := fdd.Recv.List[0].Type.(*ast.StarExpr); ok {
							if id, ok := se.X.(*ast.Ident); ok {
								name = "(*" + id.Name + ")." + name
							}
						}
					}
					fn = name
				}
			}
			s := site{file: path, fset: fset, pos: call.Pos(), fn: fn}
			if sel.Sel.Name == "Setrlimit" {
				setSites = append(setSites, s)
			} else {
				getSites = append(getSites, s)
			}
			return true
		})
	}
	if mirrorBody == nil || mirrorGF == nil {
		t.Fatal("(*supSession).mirrorExit not found")
	}

	// R-A + R-C: the only RLIMIT_CORE budget write lives in mirrorExit.
	if len(setSites) != 1 {
		t.Fatalf("R-A: RLIMIT_CORE Setrlimit sites = %d, want exactly 1 (in (*supSession).mirrorExit)", len(setSites))
	}
	for _, s := range setSites {
		if s.fn != "(*supSession).mirrorExit" {
			t.Errorf("R-A: RLIMIT_CORE Setrlimit at %s is in %s, want (*supSession).mirrorExit (a write at supervisor start would strip the worker's dump budget: MH2b)", s.fset.Position(s.pos), s.fn)
		}
	}
	for _, s := range getSites {
		if s.fn != "(*supSession).mirrorExit" {
			t.Errorf("R-C: RLIMIT_CORE Getrlimit at %s is in %s, want (*supSession).mirrorExit only", s.fset.Position(s.pos), s.fn)
		}
	}

	// R-A (value) + R-B: the write sets exactly Cur=0, and it precedes the
	// disposition reset and the self-kill in mirrorExit's signaled branch.
	// The value pin closes F03-FM-07: mutant N7 (rl.Cur = rl.Max) passed
	// the previous location-only pin — Cur=Max would RAISE the dump budget
	// instead of suppressing the mirror core.
	var setPos, resetPos, killPos, curZeroPos token.Pos
	ast.Inspect(mirrorBody, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if fun.Name == "resetSignalDefault" {
				resetPos = call.Pos()
			}
		case *ast.SelectorExpr:
			if fun.Sel.Name == "Setrlimit" {
				if limit, ok := call.Args[0].(*ast.SelectorExpr); ok && len(call.Args) > 0 && limit.Sel != nil && limit.Sel.Name == "RLIMIT_CORE" {
					setPos = call.Pos()
				}
			}
			if fun.Sel.Name == "Kill" {
				if id, ok := fun.X.(*ast.Ident); ok && syscallRoot(*mirrorGF, id) && len(call.Args) >= 1 {
					if gc, ok := call.Args[0].(*ast.CallExpr); ok {
						if gs, ok := gc.Fun.(*ast.SelectorExpr); ok && gs.Sel.Name == "Getpid" {
							killPos = call.Pos()
						}
					}
				}
			}
		}
		return true
	})
	ast.Inspect(mirrorBody, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		cur, ok := as.Lhs[0].(*ast.SelectorExpr)
		if !ok || cur.Sel.Name != "Cur" {
			return true
		}
		lit, ok := as.Rhs[0].(*ast.BasicLit)
		if ok && lit.Kind == token.INT && lit.Value == "0" {
			if curZeroPos == token.NoPos {
				curZeroPos = as.Pos()
			}
		}
		return true
	})
	if setPos == token.NoPos {
		t.Fatal("R-B: RLIMIT_CORE Setrlimit not found inside mirrorExit")
	}
	if curZeroPos == token.NoPos {
		t.Fatal("R-A: mirrorExit never assigns Cur = 0: the suppression must write the exact zero budget (rl.Cur = rl.Max would raise the dump budget instead — mutant N7)")
	}
	if !(curZeroPos < setPos) {
		t.Fatalf("R-A: the Cur=0 assignment at %s must precede the Setrlimit call at %s that applies it", mirrorGF.fset.Position(curZeroPos), mirrorGF.fset.Position(setPos))
	}
	if resetPos == token.NoPos {
		t.Fatal("R-B: resetSignalDefault call not found inside mirrorExit")
	}
	if killPos == token.NoPos {
		t.Fatal("R-B: self-kill (syscall.Kill(os.Getpid(), …)) not found inside mirrorExit")
	}
	if !(setPos < resetPos && resetPos < killPos) {
		t.Fatalf("R-B: mirrorExit ordering broken: setrlimit@%s must precede resetSignalDefault@%s and the self-kill@%s (the limit must be in force exactly when the core-action death happens, and only after the worker was reaped)", mirrorGF.fset.Position(setPos), mirrorGF.fset.Position(resetPos), mirrorGF.fset.Position(killPos))
	}
}

// TestGoProcessWorkerCoreLimitNotInherited proves the H-02 fix has no
// worker-side regression: under a raised core limit, the supervised worker's
// OWN current RLIMIT_CORE (reported by the isolated fixture itself, no core
// file involved) still matches the budget the CLI process passed down.
// The MH2b shape (Cur=0 set at supervisor start, so the worker inherits a
// zero dump budget) fails here on every supported OS.
func TestGoProcessWorkerCoreLimitNotInherited(t *testing.T) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &rl); err != nil {
		t.Skipf("RLIMIT_CORE unavailable (%v); worker inheritance NOT RUN", err)
	}
	if rl.Max == 0 {
		t.Skipf("hard RLIMIT_CORE is 0 (core dumps disabled host-wide); worker inheritance NOT RUN")
	}
	budget := rl.Max
	if rl.Cur < rl.Max {
		raised := rl
		raised.Cur = raised.Max
		if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &raised); err != nil {
			t.Skipf("cannot raise the soft core limit (%v); worker inheritance NOT RUN", err)
		}
		t.Cleanup(func() {
			_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &rl) // test-owned restore
		})
	}
	if budget == 0 {
		t.Fatal("raised core budget is 0; invariant broken")
	}

	ctx := context.Background()
	cmd := processFixture(t, ctx, "report-core-limit", filepath.Join(t.TempDir(), "r"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := runGoProcess(ctx, cmd); err != nil {
		t.Fatalf("report fixture: %v (stderr: %s)", err, stderr.String())
	}
	var cur, max uint64
	seen := false
	for _, line := range strings.Split(stdout.String(), "\n") {
		if !strings.HasPrefix(line, "RLIMIT_CORE ") {
			continue
		}
		seen = true
		for _, field := range strings.Fields(strings.TrimPrefix(line, "RLIMIT_CORE")) {
			switch {
			case strings.HasPrefix(field, "cur="):
				cur, _ = strconv.ParseUint(strings.TrimPrefix(field, "cur="), 10, 64)
			case strings.HasPrefix(field, "max="):
				max, _ = strconv.ParseUint(strings.TrimPrefix(field, "max="), 10, 64)
			}
		}
	}
	if !seen {
		t.Fatalf("worker fixture did not report its RLIMIT_CORE (stdout: %q)", stdout.String())
	}
	if cur != budget || max != budget {
		t.Fatalf("worker core limit = cur %d/max %d, want the passed-down budget %d/%d: the supervisor must not clamp the worker's dump budget (MH2b)", cur, max, budget, budget)
	}
	t.Logf("worker reports RLIMIT_CORE cur=%d max=%d (budget intact)", cur, max)
}
