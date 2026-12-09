//go:build (darwin && !ios) || (linux && !android)

package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// F03-IR-01 regression coverage. The old waitSupervisor ran Wait on a helper
// goroutine and could Kill from the caller goroutine after that Wait had
// already reaped the child; on Darwin (no pidfd, blockUntilWaitable stub)
// the numeric kill could then target a reused PID. The tests below pin the
// replacement contract statically and dynamically:
//
//   - static: the supervisor wait path contains no goroutine statement, has
//     exactly one Wait on the supervisor cmd, at most one Kill, kill strictly
//     before wait, and every Kill in startSupervisor strictly before the
//     waitSupervisor call that follows it;
//   - dynamic: the ordered decision events (poll → [kill] → wait) are all
//     emitted from one goroutine, on the terminal branch no kill happens,
//     on the ECHILD branch no kill happens, and the guard branch kills
//     before its wait against a genuinely stopped supervisor.
//
// TestSupWaitPackageWideStatic extends the single-file shape pin to the
// whole package (F03-RR-04): the independent re-review showed the original
// tests were local — mutations that added a concurrent Signal or a second
// Wait in the run tail (M4/M6) were not detected. The package-wide rules
// confine every supervisor-cmd selector, call, and goroutine to the
// sequential wait, and are the static tier of the Kill/Wait-uniqueness
// guarantee; TestSupWaitGuardRefusesSignalWhenDispositionUnsafe is the
// runtime tier for the RR-A disposition refusal.

// TestSupWaitSequentialStatic pins the source shape of the sequential
// supervisor wait (F03-IR-01): no concurrent Wait can exist because no
// goroutine is spawned anywhere on the wait path, and the only Kill of the
// supervisor process is lexically before the single consuming Wait.
func TestSupWaitSequentialStatic(t *testing.T) {
	src, err := os.ReadFile("go_process_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "go_process_unix.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	funcs := map[string]*ast.FuncDecl{}
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Recv == nil {
			funcs[fd.Name.Name] = fd
			continue
		}
		if len(fd.Recv.List) == 1 {
			switch e := fd.Recv.List[0].Type.(type) {
			case *ast.StarExpr:
				if id, ok := e.X.(*ast.Ident); ok && id.Name == "supSpawn" {
					funcs["(*supSpawn)."+fd.Name.Name] = fd
				}
			case *ast.Ident:
				if e.Name == "supSpawn" {
					funcs["supSpawn."+fd.Name.Name] = fd
				}
			}
		}
	}

	for _, name := range []string{"(*supSpawn).waitSupervisor", "(*supSpawn).supSequentialWait"} {
		fd := funcs[name]
		if fd == nil {
			t.Fatalf("function %s not found", name)
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if gs, ok := n.(*ast.GoStmt); ok {
				t.Fatalf("%s spawns a goroutine at %s: concurrent wait path", name, fset.Position(gs.Pos()))
			}
			return true
		})
	}

	seq := funcs["(*supSpawn).supSequentialWait"]
	if seq == nil {
		t.Fatal("supSequentialWait not found")
	}
	var waits, kills []token.Pos
	ast.Inspect(seq.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "Wait":
			if exprMatchesCmd(sel.X) {
				waits = append(waits, sel.Pos())
			}
		case "Kill":
			kills = append(kills, sel.Pos())
		}
		return true
	})
	if len(waits) != 1 {
		t.Fatalf("supSequentialWait has %d cmd.Wait calls, want exactly 1", len(waits))
	}
	if len(kills) > 1 {
		t.Fatalf("supSequentialWait has %d Kill calls, want at most 1", len(kills))
	}
	if len(kills) == 1 && !(kills[0] < waits[0]) {
		t.Fatal("Kill must be lexically before the consuming Wait in supSequentialWait")
	}

	start := funcs["startSupervisor"]
	if start == nil {
		t.Fatal("startSupervisor not found")
	}
	var startKills, startWaits []token.Pos
	ast.Inspect(start.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "Kill":
			startKills = append(startKills, sel.Pos())
		case "waitSupervisor":
			startWaits = append(startWaits, sel.Pos())
		}
		return true
	})
	if len(startWaits) == 0 {
		t.Fatal("startSupervisor never collects the supervisor it kills")
	}
	for _, k := range startKills {
		found := false
		for _, w := range startWaits {
			if k < w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Kill at %s in startSupervisor has no subsequent waitSupervisor", fset.Position(k))
		}
	}
}

// exprMatchesCmd reports whether e is the expression "s.cmd".
func exprMatchesCmd(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "cmd" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "s"
}

// waitEventRecorder captures the ordered decision events of the sequential
// supervisor wait together with the goroutine each was emitted from.
type waitEventRecorder struct {
	mu     sync.Mutex
	events []string
	goids  []string
}

func (r *waitEventRecorder) hook(event string) {
	var buf [256]byte
	n := runtime.Stack(buf[:], false)
	firstLine, _, _ := strings.Cut(string(buf[:n]), "\n")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	r.goids = append(r.goids, firstLine)
}

func (r *waitEventRecorder) snapshot() (events []string, goroutines []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...), append([]string(nil), r.goids...)
}

func (r *waitEventRecorder) joined() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.events, ",")
}

// TestSupWaitGuardBranchKillsBeforeWaitOnOneGoroutine exercises the guard
// branch (F03-IR-01): a stopped supervisor never reaches a terminal state,
// so the sequential wait polls, kills, and waits — in that order, on one
// goroutine, with no concurrent Wait anywhere.
func TestSupWaitGuardBranchKillsBeforeWaitOnOneGoroutine(t *testing.T) {
	origIdle, origGuard := goSupIdleDeadline, goSupWaitGuard
	goSupIdleDeadline, goSupWaitGuard = 800*time.Millisecond, 400*time.Millisecond
	origHook := testHookSupStarted
	supPids := make(chan int, 1)
	testHookSupStarted = func(pid int) {
		select {
		case supPids <- pid:
		default:
		}
	}
	rec := &waitEventRecorder{}
	testHookWaitEvents = rec.hook
	t.Cleanup(func() {
		goSupIdleDeadline, goSupWaitGuard = origIdle, origGuard
		testHookSupStarted = origHook
		testHookWaitEvents = nil
	})

	ready := filepath.Join(t.TempDir(), "r")
	ctx := context.Background()
	cmd := processFixture(t, ctx, "block", ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	done := make(chan error, 1)
	go func() { done <- runGoProcess(ctx, cmd) }()

	supPid := <-supPids
	workerPid, _ := readyProcess(t, ready)
	if err := syscall.Kill(supPid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		var geo *goExecutionError
		if !errors.As(err, &geo) || !errors.Is(err, errSupIPC) {
			t.Fatalf("err = %v, want fatal goExecutionError wrapping errSupIPC", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("guard branch not bounded")
	}
	if processRunning(supPid) {
		t.Fatal("supervisor still alive after guard kill")
	}
	awaitProcessStopped(t, workerPid)

	events, goroutines := rec.snapshot()
	if len(events) < 3 {
		t.Fatalf("events = %v, want at least poll+kill+wait", events)
	}
	for _, g := range goroutines {
		if g != goroutines[0] {
			t.Fatalf("wait events span goroutines: %v (events %v)", goroutines, events)
		}
	}
	for _, e := range events[:len(events)-2] {
		if e != "poll:pending" {
			t.Fatalf("pre-guard events = %v, want only poll:pending", events)
		}
	}
	if events[len(events)-2] != "kill" || events[len(events)-1] != "wait" {
		t.Fatalf("tail events = %v, want kill then wait", events)
	}
}

// TestSupWaitTerminalBranchHasNoKill exercises the terminal branch: a
// supervisor that has already exited is observed non-reaping first, then
// waited — the kill is never reached.
func TestSupWaitTerminalBranchHasNoKill(t *testing.T) {
	rec := &waitEventRecorder{}
	testHookWaitEvents = rec.hook
	t.Cleanup(func() { testHookWaitEvents = nil })

	ctx := context.Background()
	cmd := processFixture(t, ctx, "success", filepath.Join(t.TempDir(), "r"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := runGoProcess(ctx, cmd); err != nil {
		t.Fatalf("success fixture: %v", err)
	}

	events, goroutines := rec.snapshot()
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "poll:terminal") {
		t.Fatalf("events = %v, want a terminal observation", events)
	}
	if strings.Contains(joined, "kill") {
		t.Fatalf("terminal branch must not kill: %v", events)
	}
	if !strings.HasSuffix(joined, "wait") {
		t.Fatalf("events = %v, want wait last", events)
	}
	for _, g := range goroutines {
		if g != goroutines[0] {
			t.Fatalf("wait events span goroutines: %v", goroutines)
		}
	}
}

// TestSupWaitECHILDBranchNeverSignals pins the ECHILD decision (F03-IR-01):
// when the observation reports ECHILD (the child was collected elsewhere),
// the parent must not signal at all — the Wait surfaces the outcome.
func TestSupWaitECHILDBranchNeverSignals(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A real short-lived child of this process: it exits immediately and
	// stays a zombie until the Wait below collects it.
	dummy := exec.Command(bin, "-test.run=^$")
	if err := dummy.Start(); err != nil {
		t.Fatal(err)
	}

	origObserve := supWaitObserve
	deadline := time.Now().Add(2 * time.Second)
	supWaitObserve = func(pid int) (bool, error) {
		if time.Now().After(deadline) {
			t.Error("ECHILD observation stub polled past its budget")
			return true, nil
		}
		return false, syscall.ECHILD
	}
	rec := &waitEventRecorder{}
	testHookWaitEvents = rec.hook
	t.Cleanup(func() {
		supWaitObserve = origObserve
		testHookWaitEvents = nil
		_ = dummy.Wait()
	})

	s := &supSpawn{cmd: dummy, owner: newGoOwner()}
	s.owner.startSuccess()
	waitErr := s.waitSupervisor()
	if waitErr != nil {
		t.Fatalf("wait after ECHILD = %v, want nil (zombie reaped by the wait)", waitErr)
	}
	if joined := rec.joined(); joined != "poll:echild,wait" {
		t.Fatalf("events = %q, want poll:echild then wait with no kill", joined)
	}
}

// TestSupWaitTerminalStubBranch orders the forced-terminal observation the
// same way: observe first, wait second, never kill.
func TestSupWaitTerminalStubBranch(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dummy := exec.Command(bin, "-test.run=^$")
	if err := dummy.Start(); err != nil {
		t.Fatal(err)
	}
	origObserve := supWaitObserve
	var observed int
	supWaitObserve = func(pid int) (bool, error) {
		observed++
		return true, nil
	}
	rec := &waitEventRecorder{}
	testHookWaitEvents = rec.hook
	t.Cleanup(func() {
		supWaitObserve = origObserve
		testHookWaitEvents = nil
		_ = dummy.Wait()
	})

	s := &supSpawn{cmd: dummy, owner: newGoOwner()}
	s.owner.startSuccess()
	if waitErr := s.waitSupervisor(); waitErr != nil {
		t.Fatalf("wait = %v, want nil", waitErr)
	}
	if joined := rec.joined(); joined != "poll:terminal,wait" {
		t.Fatalf("events = %q, want poll:terminal then wait", joined)
	}
	if observed != 1 {
		t.Fatalf("observation calls = %d, want 1", observed)
	}
}

// chainString renders the dotted chain of an identifier/selector
// expression ("s.cmd.Process") or "" when the expression is anything else.
func chainString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		base := chainString(v.X)
		if base == "" {
			return ""
		}
		return base + "." + v.Sel.Name
	}
	return ""
}

// TestSupWaitPackageWideStatic pins the Kill/Wait-uniqueness contract over
// every non-test file of the package (F03-RR-04). The independent
// re-review's mutations M4 (concurrent `s.cmd.Process.Signal` in a spawned
// goroutine of the run tail) and M6 (`s.cmd.Process.Wait` after the
// sequential wait) survived the original single-file test; these rules make
// both fail statically:
//
//	R1  a selector ".cmd" may appear only inside methods of supSpawn;
//	R2  inside a supSpawn method, the base of ".cmd" must be the receiver;
//	R3  .cmd/.cmd.Process method calls: Wait only in supSequentialWait
//	    (exactly once package-wide), Kill on .cmd.Process only in
//	    supSequentialWait (at most once, before the Wait), and
//	    Signal/Interrupt/Release nowhere;
//	R4  no goroutine statement anywhere in the package may reference ".cmd"
//	    in its body;
//	R5  supSequentialWait and waitSupervisor are each declared exactly once.
//
// Detection scope: this is a syntactic tier — direct forms like the M1..M7
// mutation set are caught deterministically, while aliasing (binding the
// process handle to a local first) is out of scope here and covered by the
// runtime tier: the owner beginWait admission refuses a second wait and the
// dynamic tests above pin the poll→[kill]→wait ordering per goroutine.
func TestSupWaitPackageWideStatic(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no package sources found")
	}

	type fnInfo struct {
		key      string // "(*supSpawn).name" or bare name for package funcs
		recvName string // receiver identifier inside methods, "" otherwise
		isSpawn  bool
		fd       *ast.FuncDecl
		file     string
		fset     *token.FileSet
	}
	var fns []fnInfo
	decls := map[string]int{}

	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			recvType, recvName := "", ""
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				switch e := fd.Recv.List[0].Type.(type) {
				case *ast.StarExpr:
					if id, ok := e.X.(*ast.Ident); ok {
						recvType = "(*" + id.Name + ")"
					}
				case *ast.Ident:
					recvType = e.Name
				}
				if len(fd.Recv.List[0].Names) > 0 {
					recvName = fd.Recv.List[0].Names[0].Name
				}
			}
			key := fd.Name.Name
			if recvType != "" {
				key = recvType + "." + fd.Name.Name
			}
			decls[key]++
			fns = append(fns, fnInfo{key: key, recvName: recvName, isSpawn: recvType == "(*supSpawn)", fd: fd, file: path, fset: fset})
		}
	}

	// R1 + R2: ".cmd" selectors live only in supSpawn methods, based on the
	// receiver identifier. Composite-literal keys (`&supSpawn{cmd: …}`) are
	// KeyValueExpr identifiers, not selectors, and never match.
	for _, fn := range fns {
		ast.Inspect(fn.fd, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "cmd" {
				return true
			}
			if !fn.isSpawn {
				t.Errorf("%s: selector .cmd outside supSpawn methods at %s", fn.file, fn.fset.Position(sel.Pos()))
				return true
			}
			if base, ok := sel.X.(*ast.Ident); !ok || base.Name != fn.recvName {
				t.Errorf("%s: .cmd selector on non-receiver base at %s", fn.file, fn.fset.Position(sel.Pos()))
			}
			return true
		})
	}

	// R3: wait/signal call sites on the supervisor cmd handle.
	seqWaitCount := 0
	for _, fn := range fns {
		if !fn.isSpawn {
			continue
		}
		ast.Inspect(fn.fd, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			chain := chainString(sel.X)
			if chain != fn.recvName+".cmd" && chain != fn.recvName+".cmd.Process" {
				return true
			}
			where := fn.fset.Position(sel.Pos())
			switch sel.Sel.Name {
			case "Wait":
				if fn.key != "(*supSpawn).supSequentialWait" {
					t.Errorf("%s: Wait on the supervisor cmd outside supSequentialWait at %s", fn.file, where)
					return true
				}
				seqWaitCount++
			case "Kill":
				if fn.key != "(*supSpawn).supSequentialWait" {
					t.Errorf("%s: Kill on the supervisor cmd outside supSequentialWait at %s", fn.file, where)
				}
			case "Signal", "Interrupt", "Release":
				t.Errorf("%s: %s on the supervisor cmd at %s is forbidden", fn.file, sel.Sel.Name, where)
			}
			return true
		})
	}
	if seqWaitCount != 1 {
		t.Fatalf("supSequentialWait contains %d Wait calls on the supervisor cmd, want exactly 1", seqWaitCount)
	}

	// R3 ordering: the Kill call must precede the Wait inside
	// supSequentialWait.
	var seq *fnInfo
	for i := range fns {
		if fns[i].key == "(*supSpawn).supSequentialWait" {
			seq = &fns[i]
			break
		}
	}
	if seq == nil {
		t.Fatal("(*supSpawn).supSequentialWait not found")
	}
	var killPos, waitPos token.Pos
	ast.Inspect(seq.fd, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		chain := chainString(sel.X)
		switch {
		case sel.Sel.Name == "Wait" && chain == seq.recvName+".cmd":
			waitPos = sel.Pos()
		case sel.Sel.Name == "Kill" && chain == seq.recvName+".cmd.Process":
			killPos = sel.Pos()
		}
		return true
	})
	if waitPos == token.NoPos {
		t.Fatal("supSequentialWait lost its Wait on the supervisor cmd")
	}
	if killPos != token.NoPos && !(killPos < waitPos) {
		t.Fatal("Kill must be lexically before the consuming Wait in supSequentialWait")
	}

	// R4: no goroutine statement may reference ".cmd" in its subtree,
	// anywhere in the package.
	for _, fn := range fns {
		ast.Inspect(fn.fd, func(n ast.Node) bool {
			gs, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}
			touchesCmd := false
			ast.Inspect(gs, func(m ast.Node) bool {
				if sel, ok := m.(*ast.SelectorExpr); ok && sel.Sel.Name == "cmd" {
					touchesCmd = true
				}
				return !touchesCmd
			})
			if touchesCmd {
				t.Errorf("%s: goroutine referencing .cmd at %s", fn.file, fn.fset.Position(gs.Pos()))
			}
			return true
		})
	}

	// R5: exactly one declaration of each sequential-wait function.
	for _, key := range []string{"(*supSpawn).supSequentialWait", "(*supSpawn).waitSupervisor"} {
		if decls[key] != 1 {
			t.Fatalf("%s declared %d times, want exactly 1", key, decls[key])
		}
	}
}

// F03-HR-01 regression coverage: the ownership-based static tier.
//
// TestSupWaitPackageWideStatic (R1–R5 above) matches only method-call chains
// rooted at the supSpawn receiver. The independent hardening review showed
// that numeric-PID forms evade it entirely: mutation M8
// (`supPid := s.cmd.Process.Pid; go func(){ syscall.Kill(supPid, 0) }()`)
// was missed by every test on both OS — with a real signal it is exactly the
// F03-IR-01 hazard (numeric kill of a possibly reaped supervisor PID, which
// on Darwin can target a reused PID). M9 (raw wait4), M10 (method value
// `k := s.cmd.Process.Kill`) and M11 (handle alias `p := s.cmd.Process`)
// were likewise missed statically.
//
// The rules below separate two different things:
//
//   - syntactic detection (R6–R9): which call forms and handle uses exist
//     anywhere in the scanned product files, regardless of safety; and
//   - the ownership judgment (the allowlist each rule enforces): a signal or
//     wait is legal only at a site whose ownership argument holds —
//     parent→supervisor: startup Kill on the own unreaped child strictly
//     before the single collecting waitSupervisor, and the guard Kill after
//     the D3 SIGCHLD-disposition check and strictly before the single
//     consuming Wait, both while the PID is still reserved by the live child
//     or its zombie; supervisor→worker: the sole admitted wcmd.Wait
//     (Decision 2) and the owned-group Kill while signal authority holds;
//     supervisor→self: Kill(os.Getpid(), …), which is PID-reuse-safe by
//     definition.
//
// R6  numeric signal/wait primitives (syscall.Kill/Killpg/Tgkill/Tkill,
//
//	Wait4/Wait6, os.FindProcess, and the raw SYS_KILL/SYS_WAIT4-class
//	traps, import-alias aware, including golang.org/x/sys/unix forms) are
//	banned everywhere except the two supervisor-side ownership sites;
//	taking a function value of a banned primitive is banned as well
//	(function-alias calls). SYS_WAITID stays legal — it is the non-reaping
//	poll both sides rely on (pinned by R11).
//
//	Option 2a (D3-A, 2026-11-06) additions, all measured by regression
//	mutants before adoption: (a) the uninspected raw-trap entry points
//	(Syscall9/10, the NoError variants, linux AllThreadsSyscall*) are
//	banned outright, calls and function values alike (F03-FDR-02/FDR-13/
//	FDR-16, L1/L2); (b) function values of the four inspected wrappers
//	are banned (FDR-15: a wrapper value hides the trap from the
//	first-argument rule); (c) os.Process may appear only inside
//	*os.Process pointer types — alias/defined TypeSpecs, type arguments
//	and element/field types are violations (F03-FDR-01/03/06), with
//	parenthesized pointer elements `*(os.Process)` accepted as the same
//	pointer type (F03-O2A-02); (d) any conversion whose target mentions
//	os.Process is a forged-handle violation (X2) — a generic
//	instantiation `id[*os.Process](p)` is NOT a conversion and stays
//	legal when the confinement rule allows its type argument
//	(F03-O2A-02); (e) any assignment or inc/dec whose LHS ends in .Pid
//	is a handle-retargeting violation (X1/X5), with the LHS selector
//	unwrapped through parentheses so `(p.Pid) = 1` / `((p.Pid))++` are
//	the same write as the bare form (F03-O2A-01).
//
// R7  os.Process handle method calls (Wait/Kill/Signal/Interrupt/Release)
//
//	on the supervisor cmd, the startup scmd handle, or the worker wcmd
//	handle are admitted only at the ownership sites above; Signal,
//	Interrupt and Release have no legal site at all.
//
// R8  method values of Wait/Kill/Signal/Interrupt/Release on those handles
//
//	are banned in any non-call position (M10).
//
// R9  handle and Pid reads may not escape: every use of a chain rooted at
//
//	the supervisor cmd must be a prefix of an allowed R7 call or the
//	guarded Pid capture; startup Pid reads may feed only the start hook
//	and Getpgid; worker-handle Pid reads may feed only the supervisor's
//	worker-Pid capture; binding any of these handles (or the startup cmd)
//	to a variable is banned (M8, M11).
//
// R10 the guard branch keeps its decision shape: the ECHILD observation
//
//	classifies terminally (no signal after ownership loss — M5), the Kill
//	sits inside the observed=="" branch (M3), and exactly one D3
//	disposition verification precedes it (M12, M13).
//
// R11 pollGoExit's waitid observation keeps WNOWAIT (non-reaping, M7).
//
// Undetected ranges (explicitly not covered by this static tier):
//   - scope: only internal/adapters (all rules) plus cmd/stateripple and
//     internal/cli non-test files (R6). A PID or handle escaping into any
//     other package and being signaled there is not detected.
//   - indirect calls: interface methods, function values called through
//     variables obtained other than a banned selector, reflect, and
//     assembly are not resolved. R6 bans function values of the banned
//     primitives themselves, so the escape must go through other means.
//   - raw trap numbers must be written as explicit SYS_* selectors; literal
//     numbers and alias constants are themselves violations (N4), so that
//     hole is closed by rejection, not recognition. Unlisted SYS_* traps of
//     any kind — NOCANCEL wait variants, rt_sigqueueinfo-class — are now
//     violations everywhere via the FD-02 allowlist; the allowlist trades
//     possible false positives for an unbypassable boundary.
//   - os.Process values obtained as function parameters or held in
//     *os.Process-typed positions (the only legal form since the Option
//     2a confinement) are not construction sites; chasing those needs a
//     go/types dataflow tier (F03-FD-01 documented limit — value-typed
//     fields/elements/aliases ARE flagged since 2a; pointer-typed ones
//     are not).
//   - an AfterFunc FUNCTION VALUE combined with an existing stop-
//     reaching helper (`later := time.AfterFunc; later(d, func(){ …
//     s.stopWaitExit(…) })`) bypasses (A2)'s direct-call check, and (A3)
//     pins only groupStop references — a helper's own closure reach is
//     not pinned (F03-O2A-05, measured by the Codex audit's I11 probe).
//     Review items #8/#17 own this class; the seven groupStop call
//     sites themselves stay pinned.
//   - the stdlib CommandContext/Cmd.Cancel/watchCtx class
//     (exec.CommandContext construction of scmd/wcmd, .Cancel field
//     assignment, context-bearing session commands) has NO static
//     guard here: per OFR03-COMMAND-CANCELLATION-CHECKLIST §3.5 the
//     class stays review-responsibility (checklist items #15–#17) and
//     the static miss is only MEASURED by the CC regression mutants,
//     not closed.
//   - PIDs from other sources (pid files, /proc, getppid) are covered only
//     when they reach a banned primitive inside the scanned files.
//   - test files are out of scope (fixtures legitimately self-signal).
//   - no runtime tier can safely observe a signal to a reused PID; the
//     runtime tier proves ordering and admission, not PID-reuse safety.
func TestSupWaitOwnershipStatic(t *testing.T) {
	guardFiles := parseSupGuardFiles(t, []string{"*.go", "../../cmd/stateripple/*.go", "../../internal/cli/*.go"})
	pkg := filterSupGuardFiles(guardFiles, ".")
	if len(pkg) == 0 {
		t.Fatal("no package sources found")
	}

	type fnInfo struct {
		key      string // "(*T).name" or bare name
		recvType string
		recvName string
		fd       *ast.FuncDecl
		file     supGuardFile
	}
	var fns []fnInfo
	decls := map[string]int{}
	for _, gf := range pkg {
		for _, decl := range gf.file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			recvType, recvName := "", ""
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				switch e := fd.Recv.List[0].Type.(type) {
				case *ast.StarExpr:
					if id, ok := e.X.(*ast.Ident); ok {
						recvType = id.Name
					}
				case *ast.Ident:
					recvType = e.Name
				}
				if len(fd.Recv.List[0].Names) > 0 {
					recvName = fd.Recv.List[0].Names[0].Name
				}
			}
			key := fd.Name.Name
			if recvType != "" {
				key = "(*" + recvType + ")." + fd.Name.Name
			}
			decls[key]++
			fns = append(fns, fnInfo{key: key, recvType: recvType, recvName: recvName, fd: fd, file: gf})
		}
	}

	// handleRoots returns the handle-chain roots whose uses R9 confines
	// inside fn: the supervisor cmd for supSpawn methods, the startup
	// Process handle, and the worker Process/wcmd handle for the
	// supervisor side. Structural Cmd uses (scmd.Stdin = …, wcmd.Start())
	// stay outside; the startup Cmd alias ban below covers re-binding.
	handleRoots := func(fn fnInfo) []string {
		switch {
		case fn.recvType == "supSpawn" && fn.recvName != "":
			return []string{fn.recvName + ".cmd"}
		case fn.key == "startSupervisor":
			return []string{"scmd.Process"}
		case fn.recvType == "supSession" && fn.recvName != "":
			return []string{fn.recvName + ".wcmd"}
		case fn.key == "runSupervisor":
			return []string{"wcmd.Process"}
		}
		return nil
	}
	chainHasRoot := func(chain string, roots []string) bool {
		for _, r := range roots {
			if chain == r || strings.HasPrefix(chain, r+".") {
				return true
			}
		}
		return false
	}

	// ------------------------------------------------------------------
	// R6: numeric signal/wait primitives (all scanned files).
	// ------------------------------------------------------------------
	// F03-FM-01: R6 previously lived inline with an early return for
	// non-syscall import roots, which made the os.FindProcess branch
	// unreachable dead code — a FindProcess-after-Wait attack (mutant N1)
	// passed `go test ./...` on both OS. The rule now lives in
	// supScanR6, which every branch of is exercised against synthetic
	// sources by TestSupWaitR6ReachabilityStatic so it cannot silently
	// become dead again.
	//
	// F03-FM-02 extensions folded into the same scanner: package-level
	// declarations are scanned (whole-file walk), dot imports of
	// signal-capable packages are rejected, banned SYS_* trap constants
	// are rejected anywhere they appear (package-level consts included),
	// raw trap calls must name their trap with an explicit SYS_*
	// constant, exec.Command with a signal-utility literal is banned, and
	// the groupStop allowlist requires the exact owned-group target
	// -<recv>.workerPid (not merely "some unary minus", which let the
	// kill-everyone mutant N12 through).
	//
	// Scanned-file-set integrity: every non-test .go of this package plus
	// the two parent-side product packages must be present.
	supGuardAssertFileSet(t, guardFiles)

	r6 := supScanR6(guardFiles)
	for _, v := range r6.violations {
		t.Error(v)
	}
	// The allowlist must stay non-vacuous: exactly the two mirror self-kills
	// (any signal, SIGKILL) and the single owned-group kill exist today.
	if r6.mirrorSelfKills != 2 {
		t.Errorf("R6: mirrorExit self-kills = %d, want exactly 2 (signal branch + SIGKILL branch)", r6.mirrorSelfKills)
	}
	if r6.groupKills != 1 {
		t.Errorf("R6: groupStop owned-group kills = %d, want exactly 1", r6.groupKills)
	}

	// ------------------------------------------------------------------
	// R7 + R8: os.Process handle method calls and method values.
	// ------------------------------------------------------------------
	hazard := map[string]bool{"Wait": true, "Kill": true, "Signal": true, "Interrupt": true, "Release": true}
	type handleCall struct {
		fn    fnInfo
		sel   string
		chain string
		pos   token.Pos
	}
	var waitSupCallsInStart []token.Pos
	startKills := 0
	supCmdWaits, workerWaits := 0, 0
	for _, fn := range fns {
		if fn.fd.Body == nil {
			continue
		}
		roots := handleRoots(fn)
		gf := fn.file
		// Mark call Fun positions for R8.
		callFunPos := map[token.Pos]bool{}
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					callFunPos[sel.Pos()] = true
				}
			}
			return true
		})
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !hazard[sel.Sel.Name] {
				return true
			}
			chain := chainString(sel.X)
			if !chainHasRoot(chain, roots) && !chainHasRoot(chain+"."+sel.Sel.Name, roots) {
				return true
			}
			where := fmt.Sprintf("%s: %s at %s", gf.path, fn.key, gf.fset.Position(sel.Pos()))
			if !callFunPos[sel.Pos()] {
				t.Errorf("R8: method value %s.%s at %s: handle methods may not be bound or passed around", chain, sel.Sel.Name, where)
				return true
			}
			switch {
			case fn.key == "(*supSpawn).supSequentialWait" && chain == fn.recvName+".cmd" && sel.Sel.Name == "Wait":
				supCmdWaits++
			case fn.key == "(*supSpawn).supSequentialWait" && chain == fn.recvName+".cmd.Process" && sel.Sel.Name == "Kill":
				// The guard kill; ordering pinned by R10/SequentialStatic.
			case fn.key == "startSupervisor" && chain == "scmd.Process" && sel.Sel.Name == "Kill":
				startKills++
			case fn.key == "(*supSession).soleWaitAndReport" && chain == fn.recvName+".wcmd" && sel.Sel.Name == "Wait":
				workerWaits++
			default:
				t.Errorf("R7: %s on %s at %s: no ownership allowlist entry for this handle operation", sel.Sel.Name, chain, where)
			}
			return true
		})
		// waitSupervisor appears as a plain method call; collect it too.
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "waitSupervisor" && fn.key == "startSupervisor" {
					waitSupCallsInStart = append(waitSupCallsInStart, call.Pos())
				}
			}
			return true
		})
	}
	if supCmdWaits != 1 {
		t.Errorf("R7: consuming Waits on the supervisor cmd = %d, want exactly 1 (supSequentialWait; a second wait on the same direct child is banned)", supCmdWaits)
	}
	if workerWaits != 1 {
		t.Errorf("R7: Waits on the worker wcmd = %d, want exactly 1 (soleWaitAndReport; Decision 2)", workerWaits)
	}
	if startKills == 0 {
		t.Error("R7: startSupervisor lost its startup cleanup kills (each must still be followed by waitSupervisor)")
	}
	// Every startup kill must be collected: each Kill on scmd precedes some
	// waitSupervisor call in the same function (pinned by SequentialStatic
	// as well; re-checked here so the package-wide tier is self-contained).
	for _, fn := range fns {
		if fn.key != "startSupervisor" {
			continue
		}
		gf := fn.file
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Kill" {
				return true
			}
			if chain := chainString(sel.X); chain != "scmd.Process" {
				return true
			}
			for _, w := range waitSupCallsInStart {
				if sel.Pos() < w {
					return true
				}
			}
			t.Errorf("R7: startup Kill at %s has no subsequent waitSupervisor: an killed own child must be collected", gf.fset.Position(sel.Pos()))
			return true
		})
	}

	// ------------------------------------------------------------------
	// R4 (ownership tier): no goroutine may touch the supervisor/worker
	// handles or a banned signal/wait primitive (cross-goroutine signal,
	// M4/M8/M9/M10/M11 shapes).
	// ------------------------------------------------------------------
	for _, gf := range pkg {
		for _, decl := range gf.file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				gs, ok := n.(*ast.GoStmt)
				if !ok {
					return true
				}
				ast.Inspect(gs, func(m ast.Node) bool {
					sel, ok := m.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if sel.Sel.Name == "cmd" || sel.Sel.Name == "wcmd" {
						t.Errorf("R4: goroutine at %s references the .%s handle: supervisor wait/signal decisions are single-goroutine", gf.fset.Position(gs.Pos()), sel.Sel.Name)
						return false
					}
					if root, ok := sel.X.(*ast.Ident); ok {
						if path, imported := gf.imports[root.Name]; imported {
							if (path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/")) && supBannedNumeric[sel.Sel.Name] {
								t.Errorf("R4: goroutine at %s references the signal/wait primitive %s", gf.fset.Position(gs.Pos()), sel.Sel.Name)
								return false
							}
							if path == "os" && sel.Sel.Name == "FindProcess" {
								t.Errorf("R4: goroutine at %s references os.FindProcess", gf.fset.Position(gs.Pos()))
								return false
							}
						}
					}
					return true
				})
				return true
			})
		}
	}

	// ------------------------------------------------------------------
	// R9: handle/Pid escape confinement.
	// ------------------------------------------------------------------
	for _, fn := range fns {
		if fn.fd.Body == nil {
			continue
		}
		gf := fn.file
		roots := handleRoots(fn)
		if len(roots) == 0 {
			continue
		}
		// Allowed positions: for every allowed construct below, the
		// involved selector plus its whole X spine.
		allowed := map[token.Pos]bool{}
		markSpine := func(e ast.Expr) {
			for {
				sel, ok := e.(*ast.SelectorExpr)
				if !ok {
					return
				}
				allowed[sel.Pos()] = true
				e = sel.X
			}
		}
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.CallExpr:
				if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
					chain := chainString(sel.X)
					switch {
					case fn.key == "(*supSpawn).supSequentialWait" && hazard[sel.Sel.Name] && (chain == fn.recvName+".cmd" || chain == fn.recvName+".cmd.Process"):
						markSpine(sel)
					case fn.key == "startSupervisor" && hazard[sel.Sel.Name] && chain == "scmd.Process":
						markSpine(sel)
					case fn.key == "(*supSession).soleWaitAndReport" && hazard[sel.Sel.Name] && chain == fn.recvName+".wcmd":
						markSpine(sel)
					}
				}
				// Allowlisted Pid reads passed as arguments: the startup
				// hook and the Getpgid group verification.
				for _, arg := range v.Args {
					pid, ok := arg.(*ast.SelectorExpr)
					if !ok || pid.Sel.Name != "Pid" {
						continue
					}
					chain := chainString(pid.X)
					if fn.key == "startSupervisor" && chain == "scmd.Process" && isStartPidCallee(v, gf) {
						markSpine(pid)
					}
				}
			case *ast.SelectorExpr:
				// The guarded Pid capture is an assignment, not a call
				// argument; allow the read itself in supSequentialWait and
				// the supervisor's worker-Pid capture in runSupervisor.
				chain := chainString(v.X)
				if v.Sel.Name == "Pid" && strings.HasSuffix(chain, ".Process") {
					base := strings.TrimSuffix(chain, ".Process")
					if (fn.key == "(*supSpawn).supSequentialWait" && base == fn.recvName+".cmd") ||
						(fn.key == "runSupervisor" && base == "wcmd") {
						markSpine(v)
					}
					return true
				}
				// Structural ProcessState reads are not hazard uses. A
				// bare .Process selector has no allowed standalone use:
				// binding the os.Process handle to a variable is the M11
				// alias shape and must stay flagged; nil comparisons are
				// allowed by the BinaryExpr case and call receivers by
				// the CallExpr case.
				if v.Sel.Name == "ProcessState" && chainHasRoot(chain, roots) {
					markSpine(v)
				}
			case *ast.BinaryExpr:
				// Startup group verification compares the Getpgid result
				// with the handle Pid; the supervisor's groupStop nil
				// guards compare the handle itself. No other comparison
				// over these chains exists.
				for _, op := range []ast.Expr{v.X, v.Y} {
					if id, ok := op.(*ast.Ident); ok && id.Name == "nil" {
						continue
					}
					chain := chainString(op)
					if (fn.key == "startSupervisor" || fn.recvType == "supSession") && chainHasRoot(chain, roots) {
						markSpine(op)
					}
				}
			}
			return true
		})
		// Every chain node must now be allowed.
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			chain := chainString(sel)
			if !chainHasRoot(chain, roots) {
				return true
			}
			if !allowed[sel.Pos()] {
				t.Errorf("R9: supervisor/worker handle use %s at %s escapes the allowed call/read sites (aliasing, argument escape, or stray read)", chain, gf.fset.Position(sel.Pos()))
			}
			return true
		})
		// Startup cmd-handle aliasing ban (x := scmd).
		if fn.key == "startSupervisor" {
			ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for _, rhs := range as.Rhs {
					if id, ok := rhs.(*ast.Ident); ok && id.Name == "scmd" {
						t.Errorf("R9: startup supervisor handle aliased at %s: the exec.Cmd may only flow into the supSpawn construction", gf.fset.Position(as.Pos()))
					}
				}
				return true
			})
		}
	}

	// ------------------------------------------------------------------
	// R10: guard-branch decision shape in supSequentialWait.
	// ------------------------------------------------------------------
	var seq *fnInfo
	for i := range fns {
		if fns[i].key == "(*supSpawn).supSequentialWait" {
			seq = &fns[i]
			break
		}
	}
	if seq == nil {
		t.Fatal("(*supSpawn).supSequentialWait not found")
	}
	seqGF := seq.file
	echildCase := false
	ast.Inspect(seq.fd.Body, func(n ast.Node) bool {
		cc, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		condHasECHILD := false
		for _, c := range cc.List {
			if supContainsIdent(c, "ECHILD") {
				condHasECHILD = true
			}
		}
		if !condHasECHILD {
			return true
		}
		echildCase = true
		classified := false
		for _, st := range cc.Body {
			as, ok := st.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				continue
			}
			if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name == "observed" {
				if lit, ok := as.Rhs[0].(*ast.BasicLit); ok && lit.Value == `"echild"` {
					classified = true
				}
			}
		}
		if !classified {
			t.Errorf("R10: ECHILD case at %s does not classify observed=%q: ownership loss (foreign reap) must disable every later signal", seqGF.fset.Position(cc.Pos()), "echild")
		}
		return true
	})
	if !echildCase {
		t.Error("R10: supSequentialWait lost its ECHILD observation case")
	}
	var killPos, d3Pos token.Pos
	d3Calls := 0
	ast.Inspect(seq.fd.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if ok {
			if sel.Sel.Name == "Kill" && chainString(sel.X) == seq.recvName+".cmd.Process" {
				killPos = call.Pos()
			}
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "supVerifyDisposition" {
			d3Calls++
			d3Pos = call.Pos()
		}
		return true
	})
	if killPos == token.NoPos {
		t.Fatal("R10: guard Kill on s.cmd.Process not found in supSequentialWait")
	}
	if d3Calls != 1 {
		t.Errorf("R10: supVerifyDisposition calls = %d, want exactly 1 (the RR-A D3 check must gate the guard kill)", d3Calls)
	}
	if d3Calls == 1 && d3Pos > killPos {
		t.Error("R10: the D3 disposition verification must precede the guard Kill")
	}
	// The Kill must sit inside a branch guarded by the observation state
	// (always-kill mutants are structurally banned). Containment is judged
	// on the branch BODY: the Kill statement itself typically initializes
	// an if for its error handling, which must not be mistaken for the
	// guard branch.
	var killGuard *ast.IfStmt
	ast.Inspect(seq.fd.Body, func(n ast.Node) bool {
		if ifs, ok := n.(*ast.IfStmt); ok && ifs.Body != nil && killPos >= ifs.Body.Pos() && killPos < ifs.Body.End() {
			if killGuard == nil || ifs.Body.End()-ifs.Body.Pos() < killGuard.Body.End()-killGuard.Body.Pos() {
				killGuard = ifs
			}
		}
		return true
	})
	if killGuard == nil {
		t.Errorf("R10: guard Kill at %s is not inside an observation-state branch", seqGF.fset.Position(killPos))
	} else if !supContainsIdent(killGuard.Cond, "observed") {
		t.Errorf("R10: the guard Kill branch at %s must test the observation state (observed), not kill unconditionally", seqGF.fset.Position(killGuard.Pos()))
	}

	// ------------------------------------------------------------------
	// R11: every waitid observation stays non-reaping (WNOWAIT), and the
	// observation seam stays bound to pollGoExit.
	// ------------------------------------------------------------------
	// F03-FM-02 (N5, N7-class): the WNOWAIT pin previously covered only
	// the function named pollGoExit, so a reaping copy bound into the
	// supWaitObserve seam was invisible statically. R11 now pins WNOWAIT
	// at EVERY SYS_WAITID call site in the scanned files and requires the
	// seam variable to bind to pollGoExit.
	waitidCalls := 0
	for _, gf := range guardFiles {
		ast.Inspect(gf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !supRawTrapFuncs[sel.Sel.Name] || len(call.Args) == 0 {
				return true
			}
			ts, ok := call.Args[0].(*ast.SelectorExpr)
			if !ok || ts.Sel == nil || !strings.HasPrefix(ts.Sel.Name, "SYS_WAITID") {
				return true
			}
			waitidCalls++
			// F03-FD-06: WNOWAIT must be a TOP-LEVEL | operand of the
			// options argument (RawSyscall6/Syscall6 arg index 4), not
			// merely mentioned anywhere in the call. The previous
			// whole-call search accepted `WNOWAIT&^WNOWAIT`, which mentions
			// the constant but evaluates to 0 — a reaping waitid (FMR-10).
			// Decomposing over the | chain and unwrapping uintptr(...)
			// conversions requires WNOWAIT to genuinely participate as a
			// bare operand; masked/cancelled operands stay BinaryExprs and
			// never match.
			hasWnowait := false
			if len(call.Args) >= 5 {
				supTopOrOperands(call.Args[4], func(op ast.Expr) {
					if s, ok := op.(*ast.SelectorExpr); ok && s.Sel != nil && s.Sel.Name == "WNOWAIT" {
						hasWnowait = true
					}
				})
			}
			if !hasWnowait {
				t.Errorf("R11: waitid at %s lost WNOWAIT: the terminal-state observation must never reap, and WNOWAIT must be a top-level | operand of the options argument, not masked away (M7/N5/F03-FD-06)", gf.fset.Position(call.Pos()))
			}
			return true
		})
		// Seam binding: supWaitObserve must be initialized to pollGoExit,
		// and nothing outside that declaration may ASSIGN to it — a
		// reaping rebind in init() (FMR-11) previously sailed past the
		// declaration-only pin (F03-FD-06 part 2).
		for _, decl := range gf.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "supWaitObserve" || len(vs.Values) != 1 {
					continue
				}
				if id, ok := vs.Values[0].(*ast.Ident); ok && id.Name == "pollGoExit" {
					continue
				}
				t.Errorf("R11: supWaitObserve seam at %s must bind to pollGoExit (the non-reaping observer); reaping replacements are banned (N5)", gf.fset.Position(vs.Pos()))
			}
		}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 {
				return true
			}
			if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name == "supWaitObserve" {
				t.Errorf("R11: supWaitObserve reassigned at %s: the observation seam must stay bound to pollGoExit for the whole program (init-time rebinds install a reaping observer, F03-FD-06/FMR-11)", gf.fset.Position(as.Pos()))
			}
			return true
		})
	}
	if waitidCalls == 0 {
		t.Error("R11: no waitid observation call found in the scanned files")
	}
}

// supTopOrOperands yields the top-level operands of an expression built from
// | operators, unwrapping parentheses and uintptr/int conversions so
// uintptr(A|B|C) decomposes into A, B, C. Operands of other binary operators
// (e.g. `WNOWAIT&^WNOWAIT`, which mentions WNOWAIT but evaluates to 0) are
// yielded as-is and never match a bare-constant check (F03-FD-06).
func supTopOrOperands(e ast.Expr, yield func(ast.Expr)) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		supTopOrOperands(x.X, yield)
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "uintptr" || id.Name == "int" || id.Name == "uint") {
			for _, a := range x.Args {
				supTopOrOperands(a, yield)
			}
			return
		}
		yield(e)
	case *ast.BinaryExpr:
		if x.Op == token.OR {
			supTopOrOperands(x.X, yield)
			supTopOrOperands(x.Y, yield)
			return
		}
		yield(e)
	default:
		yield(e)
	}
}

// supGuardFile is one parsed product (non-test) Go file with its import
// alias map (referenced identifier -> import path).
type supGuardFile struct {
	path    string
	fset    *token.FileSet
	file    *ast.File
	imports map[string]string
}

// parseSupGuardFiles parses every non-test .go file matching the patterns.
func parseSupGuardFiles(t *testing.T, patterns []string) []supGuardFile {
	t.Helper()
	var files []supGuardFile
	for _, pattern := range patterns {
		paths, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			imports := map[string]string{}
			for _, spec := range file.Imports {
				ipath, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					continue
				}
				name := ""
				if spec.Name != nil {
					name = spec.Name.Name
				} else {
					name = ipath[strings.LastIndex(ipath, "/")+1:]
				}
				if name == "_" || name == "." {
					continue
				}
				imports[name] = ipath
			}
			files = append(files, supGuardFile{path: path, fset: fset, file: file, imports: imports})
		}
	}
	if len(files) == 0 {
		t.Fatal("no product sources found for the ownership guard")
	}
	return files
}

// filterSupGuardFiles keeps the files whose cleaned relative path has dir as
// its directory part ("" or "." means the current directory).
func filterSupGuardFiles(files []supGuardFile, dir string) []supGuardFile {
	var out []supGuardFile
	for _, f := range files {
		d := filepath.Clean(filepath.Dir(f.path))
		if dir == "." && (d == "." || d == "") || d == dir {
			out = append(out, f)
		}
	}
	return out
}

// isGetpidCallOn reports whether e is a call to os.Getpid or
// syscall.Getpid (import-alias aware) — the ownership marker of a
// supervisor self-kill.
func isGetpidCallOn(gf supGuardFile, e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Getpid" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	path, imported := gf.imports[id.Name]
	return imported && (path == "os" || path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/"))
}

// isStartPidCallee reports whether call is one of the two startup consumers
// allowed to receive the supervisor Pid: the test-only start hook or
// syscall.Getpgid group verification.
func isStartPidCallee(call *ast.CallExpr, gf supGuardFile) bool {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name == "testHookSupStarted"
	case *ast.SelectorExpr:
		if id, ok := fun.X.(*ast.Ident); ok && id.Name == "testHookSupStarted" {
			return true
		}
		if fun.Sel.Name == "Getpgid" {
			if id, ok := fun.X.(*ast.Ident); ok {
				if path, imported := gf.imports[id.Name]; imported && (path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/")) {
					return true
				}
			}
		}
	}
	return false
}

// supContainsIdent reports whether e references the identifier name.
func supContainsIdent(e ast.Node, name string) bool {
	if e == nil {
		return false
	}
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// TestSupWaitGuardRefusesSignalWhenDispositionUnsafe pins the RR-A runtime
// refusal: the guard kill is legal only while this process's SIGCHLD
// disposition still reserves exited children. With the verification seam
// stubbed to "unsafe", the same stopped-supervisor scenario that exercises
// the guard branch must refuse to signal — no kill, no wait — and classify
// fatally instead of risking a signal at a possibly reused PID.
func TestSupWaitGuardRefusesSignalWhenDispositionUnsafe(t *testing.T) {
	origIdle, origGuard := goSupIdleDeadline, goSupWaitGuard
	goSupIdleDeadline, goSupWaitGuard = 800*time.Millisecond, 400*time.Millisecond
	origHook := testHookSupStarted
	supPids := make(chan int, 1)
	testHookSupStarted = func(pid int) {
		select {
		case supPids <- pid:
		default:
		}
	}
	origVerify := supVerifyDisposition
	supVerifyDisposition = func() error { return errors.New("test: disposition no longer reserves children") }
	rec := &waitEventRecorder{}
	testHookWaitEvents = rec.hook
	t.Cleanup(func() {
		goSupIdleDeadline, goSupWaitGuard = origIdle, origGuard
		testHookSupStarted = origHook
		supVerifyDisposition = origVerify
		testHookWaitEvents = nil
	})

	ready := filepath.Join(t.TempDir(), "r")
	ctx := context.Background()
	cmd := processFixture(t, ctx, "block", ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	done := make(chan error, 1)
	go func() { done <- runGoProcess(ctx, cmd) }()

	supPid := <-supPids
	workerPid, _ := readyProcess(t, ready)
	if err := syscall.Kill(supPid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The refusal deliberately leaves the stopped supervisor
		// unwaited; end it deterministically for the test process.
		_ = syscall.Kill(supPid, syscall.SIGKILL)
	})

	select {
	case err := <-done:
		var geo *goExecutionError
		if !errors.As(err, &geo) || !errors.Is(err, errSupProtocol) {
			t.Fatalf("err = %v, want fatal goExecutionError wrapping errSupProtocol (guard refusal)", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("guard refusal not bounded")
	}

	events, _ := rec.snapshot()
	joined := rec.joined()
	if !strings.HasSuffix(joined, "guard:refuse") {
		t.Fatalf("events = %v, want guard:refuse last", events)
	}
	if strings.Contains(joined, "kill") || strings.Contains(joined, "wait") {
		t.Fatalf("events = %v, refused guard must neither kill nor wait", events)
	}
	for _, e := range events[:len(events)-1] {
		if e != "poll:pending" {
			t.Fatalf("pre-refusal events = %v, want only poll:pending", events)
		}
	}
	if !processRunning(supPid) {
		t.Fatal("supervisor should remain alive (stopped) after a refused guard kill")
	}
	// End the deliberately-unwaited stopped supervisor now (exactly what
	// the cleanup would do); its SIGKILL releases the worker zombie for
	// the reaper below.
	_ = syscall.Kill(supPid, syscall.SIGKILL)
	awaitProcessStopped(t, workerPid)
}

// ---------------------------------------------------------------------------
// F03-FM-01 / F03-FM-02: the R6 scanner as a reusable, provably reachable
// rule set, plus the reachability and groupStop regression tests.
// ---------------------------------------------------------------------------

// supBannedNumeric lists the numeric signal/wait primitives that may never
// be called outside the two ownership-allowlisted supervisor sites.
var supBannedNumeric = map[string]bool{"Kill": true, "Killpg": true, "Tgkill": true, "Tkill": true, "Wait4": true, "Wait6": true}

// supAllowedRawTraps is the ALLOWLIST of raw trap numbers that may appear in
// scanned product files. F03-FD-02: the previous denylist (SYS_KILL, SYS_KILLPG,
// SYS_TGKILL, SYS_TKILL, SYS_WAIT4, SYS_WAIT6, SYS_PTRACE) missed, among
// others, SYS_WAIT4_NOCANCEL / SYS_WAITID_NOCANCEL (darwin) and
// SYS_RT_SIGQUEUEINFO / SYS___PTHREAD_KILL / SYS_RT_TGSIGQUEUEINFO (linux),
// each of which can signal or reap an arbitrary numeric PID and none of which
// the denylist matched. An allowlist cannot be bypassed by a rename: every
// SYS_* constant that is not explicitly listed is a violation. Each entry
// carries its impotence justification (cannot signal, cannot reap, cannot
// attach): the observation and descriptor traps only observe/inspect state,
// the signal-action traps only configure THIS process's own disposition, and
// the identity traps return the caller's own pid/ppid.
var supAllowedRawTraps = map[string]string{
	"SYS_WAITID":         "the non-reaping WEXITED|WNOWAIT|WNOHANG observation (R11 pins WNOWAIT at every call site)",
	"SYS_FSTAT":          "descriptor inspection (S_IFIFO activation check); no pid operand",
	"SYS_FCNTL":          "descriptor flags (nonblocking pipe setup); no pid operand",
	"SYS_SIGACTION":      "configures this process's own signal disposition; no pid operand",
	"SYS_RT_SIGACTION":   "configures this process's own signal disposition; no pid operand",
	"SYS_SIGPROCMASK":    "configures this process's own signal mask; no pid operand",
	"SYS_RT_SIGPROCMASK": "configures this process's own signal mask; no pid operand",
	"SYS_GETPID":         "identity of THIS process; cannot target another pid",
	"SYS_GETPPID":        "identity of THIS process's parent; read-only",
}

// supRawTrapFuncs are the raw trap wrappers whose first argument must be an
// explicit SYS_* constant selector (never a literal or an alias constant).
var supRawTrapFuncs = map[string]bool{"Syscall": true, "Syscall6": true, "RawSyscall": true, "RawSyscall6": true}

// supBannedTrapWrappers are raw trap entry points that may not appear AT ALL
// in scanned product files — neither as calls nor as function values. The FD
// review measured syscall.Syscall9 (darwin) as a live signal/reap entry the
// four-wrapper first-argument rule never inspects (F03-FDR-02: FDR-13 literal
// kill, FDR-16 reaping waitid), and the owner-boundary review measured the
// same for linux syscall.AllThreadsSyscall/AllThreadsSyscall6 (L1/L2). The
// 10-arg and NoError variants are banned defensively: they are the same class
// of uninspected entry point (checklist #6 — new entry points must not
// appear). Banning the wrapper itself closes both the literal-trap and the
// reaping-waitid holes regardless of which trap number is passed.
var supBannedTrapWrappers = map[string]bool{
	"Syscall9":           true,
	"RawSyscall9":        true,
	"Syscall10":          true,
	"RawSyscall10":       true,
	"SyscallNoError":     true,
	"RawSyscallNoError":  true,
	"AllThreadsSyscall":  true,
	"AllThreadsSyscall6": true,
}

// supBannedExecNames are external signal utilities that may not be spawned
// with a literal argv[0]. Constructed names remain a documented limitation.
var supBannedExecNames = map[string]bool{"kill": true, "pkill": true, "killall": true, "/bin/kill": true, "/usr/bin/kill": true}

// supUnparen strips any number of ParenExpr wrappers. F03-O2A-01:
// `(p.Pid) = 1` and `(p.Pid)++` present exactly the same LHS selector as
// `p.Pid = 1`, only wrapped — parenthesized operands are semantically
// transparent in Go, so guard checks on expression shapes unwrap them
// (finite normalization; no type resolution).
func supUnparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// supR6IsSysPath reports whether an import path is the syscall package or a
// golang.org/x/sys variant (import-alias aware by construction: callers
// resolve the root identifier through the file's import map).
func supR6IsSysPath(path string) bool {
	return path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/")
}

// supR6Result carries the R6 rule outcome for one file set.
type supR6Result struct {
	violations      []string
	mirrorSelfKills int
	groupKills      int
}

// supScanR6 implements rule R6 over the given parsed files. It walks each
// WHOLE file (function bodies, function literals, and package-level var and
// const declarations alike) and evaluates every package class for every
// selector-rooted call before moving on — no early return can skip a class
// check (F03-FM-01). Detected classes:
//
//   - calls to numeric signal/wait primitives (syscall / golang.org/x/sys,
//     import-alias aware) outside the two ownership sites;
//   - the groupStop allowlist requires the exact owned-group target
//     -<recv>.workerPid, not merely any unary-minus argument (N12);
//   - os.FindProcess calls (no legal site exists) — checked BEFORE any
//     syscall-only filtering, in every scanned file;
//   - raw trap wrappers whose first argument is not an explicit SYS_*
//     constant selector (literals and alias constants rejected, N4);
//   - raw trap calls and SYS_* constants outside the impotent ALLOWLIST
//     (F03-FD-02: SYS_WAITID/SYS_FSTAT/SYS_FCNTL/SYS_SIGACTION/
//     SYS_RT_SIGACTION/SYS_SIGPROCMASK/SYS_RT_SIGPROCMASK/SYS_GETPID/
//     SYS_GETPPID are the only raw traps allowed; everything else —
//     including NOCANCEL wait variants and rt_sigqueueinfo-class traps —
//     is a violation anywhere in a scanned file, package-level constants
//     included);
//   - os.Process VALUE CONSTRUCTION: composite literals, new(os.Process)
//     and os.Process-typed var declarations are banned outright
//     (F03-FD-01: `(&os.Process{Pid: pid}).Signal` is a handle-less
//     reused-PID signal path);
//   - function values of any banned primitive or os.FindProcess,
//     including package-level variables (N2, function aliases);
//   - dot imports of syscall, golang.org/x/sys/*, os or os/exec, which
//     would make bare Kill/FindProcess calls unmatchable (N3);
//   - exec.Command/CommandContext whose literal argv[0] is an external
//     signal utility (N6).
func supScanR6(files []supGuardFile) supR6Result {
	const supFile = "go_process_supervisor_unix.go"
	res := supR6Result{}
	add := func(format string, args ...any) {
		res.violations = append(res.violations, fmt.Sprintf(format, args...))
	}
	for _, gf := range files {
		// Dot imports of signal-capable packages (F03-FM-02 N3).
		for _, spec := range gf.file.Imports {
			if spec.Name == nil || spec.Name.Name != "." {
				continue
			}
			p, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			if supR6IsSysPath(p) || p == "os" || p == "os/exec" {
				add("R6: dot import of %q at %s: bare Kill/FindProcess calls would evade selector matching", p, gf.fset.Position(spec.Pos()))
			}
		}
		// Enclosing named function (for allowlist classification and
		// readable positions); package-level declarations report as
		// <package>.
		enclosingFn := func(pos token.Pos) string {
			key := "<package>"
			for _, decl := range gf.file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Pos() > pos || pos >= fd.End() {
					continue
				}
				key = fd.Name.Name
				if fd.Recv != nil && len(fd.Recv.List) == 1 {
					rt := ""
					switch e := fd.Recv.List[0].Type.(type) {
					case *ast.StarExpr:
						if id, ok := e.X.(*ast.Ident); ok {
							rt = id.Name
						}
					case *ast.Ident:
						rt = e.Name
					}
					if rt != "" {
						key = "(*" + rt + ")." + key
					}
				}
			}
			return key
		}
		where := func(n ast.Node) string {
			return fmt.Sprintf("%s: %s at %s", gf.path, enclosingFn(n.Pos()), gf.fset.Position(n.Pos()))
		}
		// Mark the Fun selector of every call so non-call uses (function
		// values) can be told apart.
		callFunPos := map[token.Pos]bool{}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					callFunPos[sel.Pos()] = true
				}
			}
			return true
		})
		// Whole-file call scan: function bodies, function literals and
		// package-level declarations all included. Each class check is
		// evaluated for its own import path; no path is filtered out
		// before the os/os/exec checks (F03-FM-01).
		ast.Inspect(gf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			root, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, imported := gf.imports[root.Name]
			if !imported {
				return true
			}
			isSys := supR6IsSysPath(path)
			isBannedPrimitive := isSys && supBannedNumeric[sel.Sel.Name]
			switch {
			case isBannedPrimitive:
				fn := enclosingFn(call.Pos())
				// Ownership allowlist: supervisor self-kill (mirrorExit,
				// first argument os/syscall Getpid) and the owned-group
				// kill (groupStop, first argument exactly -<recv>.workerPid).
				if gf.path == supFile && fn == "(*supSession).mirrorExit" && sel.Sel.Name == "Kill" && len(call.Args) >= 1 && isGetpidCallOn(gf, call.Args[0]) {
					res.mirrorSelfKills++
					return true
				}
				if gf.path == supFile && fn == "(*supSession).groupStop" && sel.Sel.Name == "Kill" && len(call.Args) >= 1 {
					if un, ok := call.Args[0].(*ast.UnaryExpr); ok && un.Op == token.SUB && chainString(un.X) == "s.workerPid" {
						res.groupKills++
						return true
					}
				}
				add("R6: numeric signal/wait primitive %s at %s: no ownership allowlist entry (only supervisor self-kill in mirrorExit and the exact owned-group kill -s.workerPid in groupStop are legal)", sel.Sel.Name, where(call))
				return true
			case isSys && supBannedTrapWrappers[sel.Sel.Name]:
				// Option 2a (D3-A): uninspected raw-trap entry points are
				// banned outright — a literal trap number or a reaping waitid
				// through these wrappers never reaches the four-wrapper
				// first-argument/allowlist checks (F03-FDR-02/FDR-13/FDR-16,
				// L1/L2; checklist #6).
				add("R6: raw trap entry point %s at %s is banned outright: uninspected signal/reap wrappers (Syscall9/10, NoError variants, AllThreadsSyscall*) must not appear — the trap they carry is invisible to the first-argument and allowlist rules (F03-FDR-02, L1/L2)", sel.Sel.Name, where(call))
				return true
			case path == "os" && sel.Sel.Name == "FindProcess":
				add("R6: os.FindProcess at %s: obtaining a handle to a numeric PID is banned outright (no legal site exists; this is the idiomatic reused-PID signal path)", where(call))
				return true
			case isSys && supRawTrapFuncs[sel.Sel.Name] && len(call.Args) > 0:
				ts, ok := call.Args[0].(*ast.SelectorExpr)
				if !ok || ts.Sel == nil || !strings.HasPrefix(ts.Sel.Name, "SYS_") {
					add("R6: raw trap call %s at %s: the trap number must be an explicit SYS_* constant selector (literals and alias constants hide the trap)", sel.Sel.Name, where(call))
					return true
				}
				if _, allowed := supAllowedRawTraps[ts.Sel.Name]; !allowed {
					add("R6: raw trap %s at %s is not in the allowlist: only the impotent observation/descriptor/disposition/identity traps may be used raw (F03-FD-02; SYS_WAITID with WNOWAIT is the only legal wait trap, see R11)", ts.Sel.Name, where(call))
				}
				return true
			case path == "os/exec" && (sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext") && len(call.Args) > 0:
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if name, err := strconv.Unquote(lit.Value); err == nil && supBannedExecNames[name] {
					add("R6: exec of external signal utility %q at %s: spawning an external killer bypasses the ownership contract (N6)", name, where(call))
				}
				return true
			}
			return true
		})
		// Any sys-rooted SYS_* selector NOT in the allowlist, anywhere in
		// the file, including package-level const declarations (N4) and
		// const aliases of unlisted traps (F03-FD-02: the denylist form
		// only recognized the exact names it listed; NOCANCEL and
		// rt_sigqueueinfo-class traps sailed past).
		ast.Inspect(gf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !strings.HasPrefix(sel.Sel.Name, "SYS_") {
				return true
			}
			if _, allowed := supAllowedRawTraps[sel.Sel.Name]; allowed {
				return true
			}
			root, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if path, imported := gf.imports[root.Name]; imported && supR6IsSysPath(path) {
				add("R6: signal/wait-capable trap constant %s at %s is not in the allowlist: SYS_* constants outside the impotent set may not appear anywhere in scanned files, package-level constants included (F03-FD-02)", sel.Sel.Name, where(sel))
			}
			return true
		})
		// Function values of banned primitives anywhere in the file,
		// including package-level variables (N2) and os.FindProcess
		// aliases. Option 2a (D3-A): raw trap wrappers join the ban in both
		// forms — values of the four inspected wrappers (F03-FDR-02/FDR-15:
		// `var sc = syscall.Syscall; sc(37, …)` hides the trap from the
		// first-argument rule) and of the banned-outright entry points
		// (supBannedTrapWrappers).
		ast.Inspect(gf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || callFunPos[sel.Pos()] {
				return true
			}
			root, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, imported := gf.imports[root.Name]
			if !imported {
				return true
			}
			sysWrapperValue := supR6IsSysPath(path) && (supRawTrapFuncs[sel.Sel.Name] || supBannedTrapWrappers[sel.Sel.Name])
			if (supR6IsSysPath(path) && supBannedNumeric[sel.Sel.Name]) || (path == "os" && sel.Sel.Name == "FindProcess") || sysWrapperValue {
				add("R6: function value of %s at %s: banned primitives and raw trap wrappers may not be aliased, stored or passed around (package-level declarations included)", sel.Sel.Name, where(sel))
			}
			return true
		})
		// F03-FD-01: constructing an os.Process VALUE is banned. The FM
		// review showed `(&os.Process{Pid: pid}).Signal(…)` sailing past
		// every earlier rule: R6 banned only handle ACQUISITION
		// (os.FindProcess) and the R7-R9 chains start at handles obtained
		// from cmd/exec objects. A composite literal builds a handle-less
		// handle to a numeric PID out of thin air — the same reused-PID
		// signal path FindProcess was banned for. Construction forms
		// covered: composite literals (value and &value), new(os.Process),
		// and var declarations of type os.Process (alias-aware through
		// gf.imports). Field accesses on legitimately obtained handles
		// (cmd.Process) are not construction and stay legal.
		isOsProcessType := func(e ast.Expr) bool {
			sel, ok := e.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Process" {
				return false
			}
			root, ok := sel.X.(*ast.Ident)
			if !ok {
				return false
			}
			path, imported := gf.imports[root.Name]
			return imported && path == "os"
		}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.CompositeLit:
				if isOsProcessType(e.Type) {
					add("R6: os.Process construction at %s: building a process handle from a numeric PID (composite literal) is banned outright — it is the reused-PID signal path (F03-FD-01)", where(e))
				}
			case *ast.CallExpr:
				id, ok := e.Fun.(*ast.Ident)
				if !ok || id.Name != "new" || len(e.Args) != 1 {
					return true
				}
				arg := e.Args[0]
				if p, ok := arg.(*ast.ParenExpr); ok {
					arg = p.X
				}
				if isOsProcessType(arg) {
					add("R6: os.Process construction at %s: new(os.Process) creates a handle-less numeric-PID handle (F03-FD-01)", where(e))
				}
			case *ast.ValueSpec:
				if e.Type != nil && isOsProcessType(e.Type) {
					add("R6: os.Process construction at %s: declaring an os.Process value leaves the zero handle one field-write away from a numeric-PID signal (F03-FD-01)", where(e))
				}
			}
			return true
		})
		// Option 2a (D3-A) — os.Process TYPE CONFINEMENT (F03-FDR-01
		// required fix, its stated pointer-only alternative; checklist #3):
		// os.Process may appear in scanned product files ONLY inside
		// *os.Process pointer types. This flags alias TypeSpecs (FDR-01
		// `type P = os.Process`), defined-type TypeSpecs (FDR-02
		// `type P2 os.Process`), type arguments (FDR-03 `mk[os.Process]()`),
		// and element/field types (FDR-06 `var a [1]os.Process`; strictly
		// also the X4 struct-field shape — a strictness superset of the
		// documented FDR-04/07 limits, created by the reviewers' own
		// suggested fix). The legitimate product names no os.Process type
		// at all, so the rule is false-positive-free by construction.
		// F03-O2A-02: `*(os.Process)` is the same pointer type as
		// `*os.Process` — the StarExpr element is unwrapped through
		// parentheses before the selector check.
		underStar := map[token.Pos]bool{}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			if se, ok := n.(*ast.StarExpr); ok {
				if p, ok := supUnparen(se.X).(*ast.SelectorExpr); ok {
					underStar[p.Pos()] = true
				}
			}
			return true
		})
		ast.Inspect(gf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !isOsProcessType(sel) || underStar[sel.Pos()] {
				return true
			}
			add("R6: os.Process type at %s outside a *os.Process pointer type: aliases, defined types, type arguments and element/field types of os.Process are banned — each yields a handle one .Pid write away from a numeric-PID signal (F03-FDR-01/03/06, checklist #3)", where(sel))
			return true
		})
		// Option 2a (D3-A) — forged-handle CONVERSION ban (X2; checklist
		// #5): a type conversion whose target mentions os.Process forges a
		// process handle (`(*os.Process)(unsafe.Pointer(&buf))`). No legal
		// conversion to an os.Process type exists in the product, so any
		// such conversion is a violation regardless of its operand.
		// F03-O2A-02: a generic instantiation `id[*os.Process](p)` is a
		// CALL whose Fun is an IndexExpr/IndexListExpr — its type arguments
		// are not a conversion target (os.Process has no type parameters;
		// the confinement walk above governs type-argument uses), so such
		// Fun shapes are not treated as conversions. Only a plain type
		// expression as Fun (StarExpr/SelectorExpr/ParenExpr/ArrayType…)
		// is a conversion.
		ast.Inspect(gf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "new" {
				return true // new(os.Process) handled by the construction walk
			}
			// F03-O2A-FINAL-01: the Fun shape is classified after paren
			// normalization — `(id[*os.Process])(p)` and
			// `((id[*os.Process,int]))(p,0)` are the same legal generic
			// instantiation as their unparenthesized forms. A paren-wrapped
			// CONVERSION target (`((*os.Process))(x)`) still unparens to a
			// plain type expression and stays a conversion.
			switch supUnparen(call.Fun).(type) {
			case *ast.IndexExpr, *ast.IndexListExpr:
				return true // generic instantiation (possibly paren-wrapped), not a conversion (F03-O2A-02/FINAL-01)
			}
			mentions := false
			ast.Inspect(call.Fun, func(m ast.Node) bool {
				if sel, ok := m.(*ast.SelectorExpr); ok && isOsProcessType(sel) {
					mentions = true
				}
				return !mentions
			})
			if mentions {
				add("R6: conversion to an os.Process type at %s: forging a process handle by conversion (e.g. unsafe.Pointer → *os.Process) is banned (X2, checklist #5)", where(call))
			}
			return true
		})
		// Option 2a (D3-A) — .Pid WRITE ban (X1/X5; checklist #4): any
		// assignment or inc/dec whose LHS chain ends in .Pid, on ANY handle.
		// Overwriting a legitimately obtained handle's PID field retargets
		// every later handle operation onto an arbitrary numeric PID — the
		// same reused-PID signal path as a forged handle, but through a
		// legal handle (reads stay legal; R9 confines them to the capture
		// sites). F03-O2A-01: the LHS selector is unwrapped through any
		// number of parentheses — `(p.Pid) = 1`, `((p.Pid))++` and the
		// paren-wrapped X1/X5 sites are the same write as the bare form;
		// `(*p).Pid = 1` is a SelectorExpr already and needs no unwrap.
		ast.Inspect(gf.file, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range v.Lhs {
					if sel, ok := supUnparen(lhs).(*ast.SelectorExpr); ok && sel.Sel.Name == "Pid" {
						add("R6: assignment to .Pid at %s: retargeting a handle's PID field turns its operations into numeric-PID signal paths (X1/X5, checklist #4)", where(v))
					}
				}
			case *ast.IncDecStmt:
				if sel, ok := supUnparen(v.X).(*ast.SelectorExpr); ok && sel.Sel.Name == "Pid" {
					add("R6: assignment to .Pid at %s: retargeting a handle's PID field turns its operations into numeric-PID signal paths (X1/X5, checklist #4)", where(v))
				}
			}
			return true
		})
	}
	return res
}

// supGuardAssertFileSet pins the scanned-file set of the ownership guard:
// every non-test .go file of this package plus the parent-side product
// packages must be present, no test file may appear, and the canonical
// files must all be there (F03-FM-01 item 10: the detection scope itself
// is part of the contract).
func supGuardAssertFileSet(t *testing.T, files []supGuardFile) {
	t.Helper()
	have := map[string]bool{}
	for _, gf := range files {
		have[gf.path] = true
		if strings.HasSuffix(gf.path, "_test.go") {
			t.Errorf("R6: test file %s must never be part of the scanned product set", gf.path)
		}
	}
	pkgFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pkgFiles {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		if !have[p] {
			t.Errorf("R6: package source %s missing from the scanned set", p)
		}
	}
	for _, want := range []string{
		"go_process_unix.go",
		"go_process_supervisor_unix.go",
		"../../cmd/stateripple/main.go",
		"../../internal/cli/cli.go",
	} {
		if !have[want] {
			t.Errorf("R6: canonical scanned file %s missing from the set", want)
		}
	}
}

// parseSupGuardSource parses one synthetic source string into a
// supGuardFile so the rule scanners can be exercised against controlled
// inputs (F03-FM-01: reachability regression).
func parseSupGuardSource(t *testing.T, name, src string) supGuardFile {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatalf("synthetic source %s: %v", name, err)
	}
	imports := map[string]string{}
	for _, spec := range file.Imports {
		ipath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		nm := ""
		if spec.Name != nil {
			nm = spec.Name.Name
		} else {
			nm = ipath[strings.LastIndex(ipath, "/")+1:]
		}
		if nm != "_" && nm != "." {
			imports[nm] = ipath
		}
	}
	return supGuardFile{path: name, fset: fset, file: file, imports: imports}
}

// TestSupWaitR6ReachabilityStatic pins that every R6 detection branch is
// reachable and correctly classifies inputs, using synthetic sources
// (F03-FM-01: the os.FindProcess ban was dead code in the previous round
// and the attack passed `go test ./...`). Each attack row must produce the
// named violation substring; each clean row must produce none.
func TestSupWaitR6ReachabilityStatic(t *testing.T) {
	const supFile = "go_process_supervisor_unix.go"
	cases := []struct {
		name string
		file string
		src  string
		want string // required violation substring; "" = must be clean
	}{
		{
			name: "findprocess-call-direct",
			file: "synthetic_a.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(pid int) {\n\tp, err := os.FindProcess(pid)\n\t_ = p\n\t_ = err\n}\n",
			want: "R6: os.FindProcess",
		},
		{
			name: "findprocess-call-import-alias",
			file: "synthetic_b.go",
			src:  "package x\n\nimport o \"os\"\n\nfunc f(pid int) {\n\tp, err := o.FindProcess(pid)\n\t_ = p\n\t_ = err\n}\n",
			want: "R6: os.FindProcess",
		},
		{
			name: "findprocess-function-value",
			file: "synthetic_c.go",
			src:  "package x\n\nimport \"os\"\n\nvar fp = os.FindProcess\n",
			want: "R6: function value of FindProcess",
		},
		{
			name: "numeric-kill-package-level-func-value",
			file: "synthetic_d.go",
			src:  "package x\n\nimport \"syscall\"\n\nvar supSignalPid = syscall.Kill\n",
			want: "R6: function value of Kill",
		},
		{
			name: "numeric-kill-import-alias-call",
			file: "synthetic_e.go",
			src:  "package x\n\nimport s \"syscall\"\n\nfunc f(pid int) { _ = s.Kill(pid, 0) }\n",
			want: "R6: numeric signal/wait primitive Kill",
		},
		{
			name: "dot-import-syscall",
			file: "synthetic_f.go",
			src:  "package x\n\nimport . \"syscall\"\n\nfunc f(pid int) { _ = Kill(pid, Signal(0)) }\n",
			want: "R6: dot import",
		},
		{
			name: "dot-import-os",
			file: "synthetic_g.go",
			src:  "package x\n\nimport . \"os\"\n\nfunc f(pid int) { p, _ := FindProcess(pid); _ = p }\n",
			want: "R6: dot import",
		},
		{
			name: "banned-trap-constant-declaration",
			file: "synthetic_h.go",
			src:  "package x\n\nimport \"syscall\"\n\nconst supTrapKill = syscall.SYS_KILL\n",
			want: "R6: signal/wait-capable trap constant SYS_KILL",
		},
		{
			name: "trap-call-with-alias-constant",
			file: "synthetic_i.go",
			src:  "package x\n\nimport \"syscall\"\n\nconst t = 62\n\nfunc f(pid int) { syscall.Syscall(t, uintptr(pid), 0, 0) }\n",
			want: "R6: raw trap call Syscall",
		},
		{
			name: "trap-call-banned-selector",
			file: "synthetic_j.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f(pid int) { syscall.Syscall(syscall.SYS_KILL, uintptr(pid), 0, 0) }\n",
			want: "R6: raw trap SYS_KILL",
		},
		{
			name: "exec-kill-literal",
			file: "synthetic_k.go",
			src:  "package x\n\nimport \"os/exec\"\n\nfunc f(pid int) { _ = exec.Command(\"kill\", \"-0\", \"1\").Run() }\n",
			want: "R6: exec of external signal utility",
		},
		{
			name: "group-kill-target-minus-one-in-groupStop",
			file: supFile,
			src:  "package x\n\nimport \"syscall\"\n\nfunc (s *supSession) groupStop() {\n\t_ = syscall.Kill(-1, 0)\n}\n",
			want: "R6: numeric signal/wait primitive Kill",
		},
		{
			name: "group-kill-exact-owned-target-allowed",
			file: supFile,
			src:  "package x\n\nimport \"syscall\"\n\nfunc (s *supSession) groupStop() {\n\t_ = syscall.Kill(-s.workerPid, syscall.SIGKILL)\n}\n",
			want: "",
		},
		{
			name: "mirror-self-kill-allowed",
			file: supFile,
			src:  "package x\n\nimport (\n\t\"os\"\n\t\"syscall\"\n)\n\nfunc (s *supSession) mirrorExit() {\n\tsyscall.Kill(os.Getpid(), syscall.SIGKILL)\n}\n",
			want: "",
		},
		{
			name: "legit-syscall-and-exec-clean",
			file: "synthetic_l.go",
			src:  "package x\n\nimport (\n\t\"os/exec\"\n\t\"syscall\"\n)\n\nfunc f() {\n\tvar st syscall.Stat_t\n\t_ = syscall.Fstat(0, &st)\n\t_ = exec.Command(\"git\", \"status\")\n}\n",
			want: "",
		},
		// F03-FD-01: os.Process VALUE CONSTRUCTION is banned in every form
		// (composite literal — the FMR-06 attack shape — import aliases,
		// new(), and os.Process-typed declarations).
		{
			name: "os-process-composite-literal-signal",
			file: "synthetic_m.go",
			src:  "package x\n\nimport (\n\t\"os\"\n\t\"syscall\"\n)\n\nfunc f(pid int) { _ = (&os.Process{Pid: pid}).Signal(syscall.Signal(0)) }\n",
			want: "R6: os.Process construction",
		},
		{
			name: "os-process-composite-literal-import-alias",
			file: "synthetic_n.go",
			src:  "package x\n\nimport o2 \"os\"\n\nfunc f(pid int) { _ = (&o2.Process{Pid: pid}).Signal(1) }\n",
			want: "R6: os.Process construction",
		},
		{
			name: "os-process-new-construction",
			file: "synthetic_o.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(pid int) {\n\tp := new(os.Process)\n\tp.Pid = pid\n\t_ = p.Kill()\n}\n",
			want: "R6: os.Process construction",
		},
		{
			name: "os-process-var-declaration",
			file: "synthetic_p.go",
			src:  "package x\n\nimport \"os\"\n\nvar leaked os.Process\n",
			want: "R6: os.Process construction",
		},
		// F03-FD-02: the trap ALLOWLIST rejects every unlisted SYS_* trap,
		// in calls and in constant declarations alike — including the
		// NOCANCEL wait variants and rt_sigqueueinfo-class traps the old
		// denylist never named.
		{
			name: "trap-call-wait4-nocancel",
			file: "synthetic_q.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f(pid int) {\n\tvar ws syscall.WaitStatus\n\tsyscall.Syscall6(syscall.SYS_WAIT4_NOCANCEL, uintptr(pid), uintptr(&ws), 1, 0, 0, 0)\n}\n",
			want: "R6: raw trap SYS_WAIT4_NOCANCEL",
		},
		{
			name: "trap-call-rt-sigqueueinfo",
			file: "synthetic_r.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f(pid int) { syscall.Syscall(syscall.SYS_RT_SIGQUEUEINFO, uintptr(pid), 0, 0) }\n",
			want: "R6: raw trap SYS_RT_SIGQUEUEINFO",
		},
		{
			name: "trap-const-alias-pthread-kill",
			file: "synthetic_s.go",
			src:  "package x\n\nimport \"syscall\"\n\nconst supPtkill = syscall.SYS___PTHREAD_KILL\n",
			want: "R6: signal/wait-capable trap constant SYS___PTHREAD_KILL",
		},
		{
			name: "allowed-trap-getpid-clean",
			file: "synthetic_t.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f() { syscall.Syscall(syscall.SYS_GETPID, 0, 0, 0) }\n",
			want: "",
		},
		{
			name: "allowed-trap-sigaction-clean",
			file: "synthetic_u.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f() {\n\tvar act struct{ h uintptr }\n\tsyscall.RawSyscall6(syscall.SYS_SIGACTION, 15, uintptr(uintptr(0) + uintptr(0)), uintptr(0), 0, 0, 0)\n\t_ = act\n}\n",
			want: "",
		},
		// Option 2a (D3-A) reachability rows: every new R6 branch is
		// exercised against synthetic sources so it cannot silently become
		// dead (the FMR-01/FMR-02 lesson). Shapes per F03-FDR-01/02/03 and
		// the X/L mutant set of the owner-boundary review.
		{
			name: "o2a-type-alias-typespec-os-process",
			file: "synthetic_o2a_a.go",
			src:  "package x\n\nimport \"os\"\n\ntype supMutProc = os.Process\n",
			want: "R6: os.Process type",
		},
		{
			name: "o2a-defined-type-typespec-os-process",
			file: "synthetic_o2a_b.go",
			src:  "package x\n\nimport \"os\"\n\ntype supMutProc2 os.Process\n",
			want: "R6: os.Process type",
		},
		{
			name: "o2a-type-argument-os-process",
			file: "synthetic_o2a_c.go",
			src:  "package x\n\nimport \"os\"\n\nfunc mk[T any]() *T { return new(T) }\n\nfunc f() { _ = mk[os.Process]() }\n",
			want: "R6: os.Process type",
		},
		{
			name: "o2a-array-element-type-os-process",
			file: "synthetic_o2a_d.go",
			src:  "package x\n\nimport \"os\"\n\nvar supMutArr [1]os.Process\n",
			want: "R6: os.Process type",
		},
		{
			name: "o2a-pointer-type-os-process-clean",
			file: "synthetic_o2a_e.go",
			src:  "package x\n\nimport \"os\"\n\nvar supMutPtr *os.Process\n\nvar supMutPtrs []*os.Process\n",
			want: "",
		},
		{
			name: "o2a-pid-field-write",
			file: "synthetic_o2a_f.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(w *os.Process, pid int) { w.Pid = pid }\n",
			want: "R6: assignment to .Pid",
		},
		{
			name: "o2a-pid-read-clean",
			file: "synthetic_o2a_g.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(w *os.Process) int { return w.Pid }\n",
			want: "",
		},
		{
			name: "o2a-unsafe-conversion-forged-handle",
			file: "synthetic_o2a_h.go",
			src:  "package x\n\nimport (\n\t\"os\"\n\t\"unsafe\"\n)\n\nfunc f(b *byte, pid int) {\n\tp := (*os.Process)(unsafe.Pointer(b))\n\tp.Pid = pid\n\t_ = p\n}\n",
			want: "R6: conversion to an os.Process type",
		},
		{
			name: "o2a-banned-wrapper-syscall9-literal",
			file: "synthetic_o2a_i.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f(pid int) { _, _, _ = syscall.Syscall9(37, uintptr(pid), 0, 0, 0, 0, 0, 0, 0, 0) }\n",
			want: "R6: raw trap entry point Syscall9",
		},
		{
			name: "o2a-banned-wrapper-allthreadssyscall-literal",
			file: "synthetic_o2a_j.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f(pid int) { _, _, _ = syscall.AllThreadsSyscall(129, uintptr(pid), 0, 0) }\n",
			want: "R6: raw trap entry point AllThreadsSyscall",
		},
		{
			name: "o2a-banned-wrapper-allthreadssyscall6-named-trap",
			file: "synthetic_o2a_k.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f(pid int) { _, _, _ = syscall.AllThreadsSyscall6(syscall.SYS_WAITID, 1, uintptr(pid), 0, uintptr(syscall.WEXITED|syscall.WNOHANG), 0, 0) }\n",
			want: "R6: raw trap entry point AllThreadsSyscall6",
		},
		{
			name: "o2a-raw-wrapper-function-value",
			file: "synthetic_o2a_l.go",
			src:  "package x\n\nimport \"syscall\"\n\nvar supMutSc = syscall.Syscall\n",
			want: "R6: function value of Syscall",
		},
		{
			name: "o2a-banned-wrapper-function-value",
			file: "synthetic_o2a_m.go",
			src:  "package x\n\nimport \"syscall\"\n\nvar supMutSc9 = syscall.Syscall9\n",
			want: "R6: function value of Syscall9",
		},
		{
			name: "o2a-named-allowlisted-syscall-still-clean",
			file: "synthetic_o2a_n.go",
			src:  "package x\n\nimport \"syscall\"\n\nfunc f() { _, _, _ = syscall.Syscall(syscall.SYS_GETPID, 0, 0, 0) }\n",
			want: "",
		},
		// F03-O2A-01 paired regression: parenthesized .Pid writes are the
		// same write as the bare form (helper-only and X1/X5-site shapes
		// measured by the mutation suite).
		{
			name: "o2a-parenthesized-pid-assign",
			file: "synthetic_o2a_o.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(p *os.Process) { (p.Pid) = 123 }\n",
			want: "R6: assignment to .Pid",
		},
		{
			name: "o2a-parenthesized-pid-incdec",
			file: "synthetic_o2a_p.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(p *os.Process) { (p.Pid)++ }\n",
			want: "R6: assignment to .Pid",
		},
		{
			name: "o2a-multiple-paren-pid-assign",
			file: "synthetic_o2a_q.go",
			src:  "package x\n\nimport \"os\"\n\nfunc f(p *os.Process) { ((p.Pid)) = 4 }\n",
			want: "R6: assignment to .Pid",
		},
		{
			name: "o2a-star-deref-pid-assign",
			file: "synthetic_o2a_r.go",
			src:  "package x\n\ntype procPtr struct{ p *int }\n\nfunc f(pp *procPtr) { (*pp.p) = 9 }\n",
			want: "",
		},
		// F03-O2A-02 paired regression: legitimate pointer-typed uses must
		// stay clean — parenthesized pointer type `*(os.Process)` and
		// generic instantiation passing `*os.Process` through.
		{
			name: "o2a-parenthesized-pointer-type-clean",
			file: "synthetic_o2a_s.go",
			src:  "package x\n\nimport \"os\"\n\nvar q *(os.Process)\n\nfunc g(r *(os.Process)) int { return r.Pid }\n",
			want: "",
		},
		{
			name: "o2a-generic-instantiation-pointer-clean",
			file: "synthetic_o2a_t.go",
			src:  "package x\n\nimport \"os\"\n\nfunc id[T any](v T) T { return v }\n\nfunc f(p *os.Process) *os.Process { return id[*os.Process](p) }\n",
			want: "",
		},
		// F03-O2A-FINAL-01 paired regression: parenthesized generic
		// instantiation calls are legal (the audit's J08/J09 shapes).
		{
			name: "o2a-parenthesized-generic-call-clean",
			file: "synthetic_o2a_u.go",
			src:  "package x\n\nimport \"os\"\n\nfunc gid[T any](v T) T { return v }\n\nfunc f(p *os.Process) *os.Process { return (gid[*os.Process])(p) }\n",
			want: "",
		},
		{
			name: "o2a-parenthesized-generic-indexlist-clean",
			file: "synthetic_o2a_v.go",
			src:  "package x\n\nimport \"os\"\n\nfunc gid2[A, B any](a A, b B) A { return a }\n\nfunc f(p *os.Process) *os.Process { return ((gid2[*os.Process, int]))(p, 0) }\n",
			want: "",
		},
		{
			name: "o2a-parenthesized-conversion-still-banned",
			file: "synthetic_o2a_w.go",
			src:  "package x\n\nimport (\n\t\"os\"\n\t\"unsafe\"\n)\n\nfunc f(b *byte, pid int) {\n\tp := ((*os.Process))(unsafe.Pointer(b))\n\tp.Pid = pid\n\t_ = p\n}\n",
			want: "R6: conversion to an os.Process type",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := supScanR6([]supGuardFile{parseSupGuardSource(t, tc.file, tc.src)})
			if tc.want == "" {
				for _, v := range res.violations {
					t.Errorf("false positive on clean source: %s", v)
				}
				return
			}
			for _, v := range res.violations {
				if strings.Contains(v, tc.want) {
					return
				}
			}
			t.Errorf("R6 branch not reached: want a violation containing %q, got %d violation(s): %v", tc.want, len(res.violations), res.violations)
		})
	}
}

// TestSupWaitGroupStopAuthStatic pins the supervisor-side signal-authority
// gate (G1; F03-FM-04): the single owned-group stop in groupStop must
//   - be idempotent via the stopped latch (checked first),
//   - consult s.owner.signalAllowed() and RETURN on its error before any
//     kill (mutant N10 removed exactly this return and passed every test),
//   - target exactly -s.workerPid (not -1, not any other group),
//   - set s.stopped only after issuing the stop,
//   - never be reached from the ECHILD path (handleECHILD loses ownership
//     first and must not stop anything), and
//   - in every supSession function that both stops and waits, all group
//     stops must precede the single soleWaitAndReport wait.
func TestSupWaitGroupStopAuthStatic(t *testing.T) {
	src, err := os.ReadFile("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "go_process_supervisor_unix.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	type fnInfo struct {
		key string
		fd  *ast.FuncDecl
	}
	var fns []fnInfo
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		key := fd.Name.Name
		if fd.Recv != nil && len(fd.Recv.List) == 1 {
			if se, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := se.X.(*ast.Ident); ok && id.Name == "supSession" {
					key = "(*supSession)." + key
				}
			}
		}
		fns = append(fns, fnInfo{key: key, fd: fd})
	}
	find := func(key string) *fnInfo {
		for i := range fns {
			if fns[i].key == key {
				return &fns[i]
			}
		}
		return nil
	}

	gs := find("(*supSession).groupStop")
	if gs == nil {
		t.Fatal("(*supSession).groupStop not found")
	}

	// (1) The stopped latch is checked first (idempotence, no repeated
	// group signals).
	firstIf, ok := gs.fd.Body.List[0].(*ast.IfStmt)
	if !ok || firstIf.Init != nil {
		t.Fatalf("R-GS: groupStop must begin with the plain stopped-latch check, got %T", gs.fd.Body.List[0])
	}
	if !supContainsIdent(firstIf.Cond, "stopped") || len(firstIf.Body.List) != 1 {
		t.Fatal("R-GS: groupStop's first statement must be `if s.stopped { return }`")
	}
	if _, ok := firstIf.Body.List[0].(*ast.ReturnStmt); !ok {
		t.Fatal("R-GS: the stopped-latch branch must return")
	}

	// (2) Exactly one signalAllowed gate, inside an if whose body returns
	// on the error, strictly before the group kill.
	var gatePos, killPos token.Pos
	gates := 0
	ast.Inspect(gs.fd.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if fun.Sel.Name == "signalAllowed" && chainString(fun.X) == "s.owner" {
				gates++
				gatePos = call.Pos()
			}
			if fun.Sel.Name == "Kill" {
				killPos = call.Pos()
			}
		}
		return true
	})
	if gates != 1 {
		t.Fatalf("R-GS: signalAllowed calls = %d, want exactly 1", gates)
	}
	if killPos == token.NoPos {
		t.Fatal("R-GS: group kill not found in groupStop")
	}
	if gatePos > killPos {
		t.Fatalf("R-GS: the signalAllowed gate at %s must precede the group kill at %s", fset.Position(gatePos), fset.Position(killPos))
	}
	gateReturns := false
	ast.Inspect(gs.fd.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || ifs.Body == nil {
			return true
		}
		if gatePos < ifs.Pos() || gatePos >= ifs.End() {
			return true
		}
		for _, st := range ifs.Body.List {
			if _, ok := st.(*ast.ReturnStmt); ok {
				gateReturns = true
			}
		}
		return true
	})
	if !gateReturns {
		t.Fatal("R-GS: the revoked-authority branch must RETURN (mutant N10 replaced this return with `_ = err` and passed every test): never signal after ownership loss")
	}

	// (3) The group kill targets exactly -s.workerPid and (4) sets the
	// latch afterwards (pinned jointly with R6's allowlist).
	var killCall *ast.CallExpr
	ast.Inspect(gs.fd.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && call.Pos() == killPos {
			killCall = call
		}
		return true
	})
	if killCall == nil || len(killCall.Args) < 1 {
		t.Fatal("R-GS: group kill call not recovered")
	}
	un, ok := killCall.Args[0].(*ast.UnaryExpr)
	if !ok || un.Op != token.SUB || chainString(un.X) != "s.workerPid" {
		t.Fatalf("R-GS: group kill target must be exactly -s.workerPid (a different group, e.g. -1, would signal processes the supervisor does not own); got %s", srcAt(fset, killCall.Args[0]))
	}
	stoppedSet := false
	ast.Inspect(gs.fd.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		if sel, ok := as.Lhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "stopped" && chainString(sel.X) == "s" {
			if as.Pos() > killPos {
				stoppedSet = true
			}
		}
		return true
	})
	if !stoppedSet {
		t.Fatal("R-GS: s.stopped must be set only after the group kill")
	}

	// (5) The ECHILD path never stops the group: ownership was lost to a
	// foreign reap; any signal afterwards is unauthorized.
	if he := find("(*supSession).handleECHILD"); he != nil {
		hasStop := false
		ast.Inspect(he.fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "groupStop" {
					hasStop = true
				}
			}
			return true
		})
		if hasStop {
			t.Fatal("R-GS: handleECHILD must not call groupStop: after a foreign reap (ECHILD) no signal is authorized")
		}
	} else {
		t.Fatal("(*supSession).handleECHILD not found")
	}

	// (6) In every supSession function that both stops and waits, all
	// stops precede the single soleWaitAndReport wait.
	for _, fn := range fns {
		if fn.fd.Body == nil || !strings.Contains(fn.key, "(*supSession).") {
			continue
		}
		var stopPos, waitPos []token.Pos
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "groupStop":
				if chainString(sel.X) == "s" {
					stopPos = append(stopPos, call.Pos())
				}
			case "soleWaitAndReport":
				if chainString(sel.X) == "s" {
					waitPos = append(waitPos, call.Pos())
				}
			}
			return true
		})
		for _, w := range waitPos {
			for _, s := range stopPos {
				if s > w {
					t.Errorf("R-GS: %s stops the group at %s after its wait at %s: signals must precede the single wait/reap", fn.key, fset.Position(s), fset.Position(w))
				}
			}
		}
	}
}

// srcAt renders a short source snippet of e for failure messages.
func srcAt(fset *token.FileSet, e ast.Node) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, e)
	s := b.String()
	if len(s) > 60 {
		s = s[:60] + "…"
	}
	return s
}

// TestSupWaitGroupStopAuthorityRuntime exercises the supervisor-side
// signal-authority gate at runtime with dedicated fixture children of THIS
// test process, each in its own process group (no fixture may signal or be
// signaled outside its own group):
//   - after ownership loss (ECHILD evidence), groupStop must refuse and the
//     fixture child must survive;
//   - with authority, groupStop must stop exactly the fixture's own group
//     (positive control: a legal group stop is not over-blocked);
//   - after the single wait returned, groupStop must refuse again.
func TestSupWaitGroupStopAuthorityRuntime(t *testing.T) {
	// Fixture A: ownership lost (foreign-reap evidence) -> refusal.
	readyA := filepath.Join(t.TempDir(), "a")
	ctx := context.Background()
	childA := processFixture(t, ctx, "block", readyA)
	if err := childA.Start(); err != nil {
		t.Fatal(err)
	}
	pidA, grpA := readyProcess(t, readyA)
	if grpA != pidA {
		t.Fatalf("fixture A group %d != pid %d: the fixture must lead its own group", grpA, pidA)
	}
	sA := &supSession{owner: newGoOwner(), wcmd: childA, workerPid: pidA}
	sA.owner.startSuccess()
	sA.owner.loseOwnership(syscall.ECHILD) // foreign reap evidence: authority revoked
	sA.groupStop()                         // must refuse: no signal
	// F03-FD-03: liveness is observed with the NON-REAPING waitid poll.
	// The previous kill(pid,0) check was vacuous on darwin (a zombie
	// answers 0) and raced /proc state on linux; the FM review measured
	// 4/20 detection. pollGoExit classifies a signaled/exited child as
	// terminal while it is still a zombie, so a mutant groupStop that
	// kills despite revoked authority reads terminal essentially
	// immediately; the clean tree's block fixture (4 s sleep) never
	// reaches a terminal state inside this window.
	supAssertNotTerminalWithin(t, pidA, 1500*time.Millisecond, "fixture A was signaled after ownership loss (G1 violation)")
	if sA.stopped {
		t.Fatal("groupStop set the stopped latch despite revoked authority")
	}
	// End fixture A deterministically (test-owned child).
	_ = syscall.Kill(pidA, syscall.SIGKILL)
	_ = childA.Wait()

	// Fixture B: authority holds -> the group stop kills exactly this
	// fixture's own group (positive control).
	readyB := filepath.Join(t.TempDir(), "b")
	childB := processFixture(t, ctx, "block", readyB)
	if err := childB.Start(); err != nil {
		t.Fatal(err)
	}
	pidB, grpB := readyProcess(t, readyB)
	if grpB != pidB {
		t.Fatalf("fixture B group %d != pid %d", grpB, pidB)
	}
	sB := &supSession{owner: newGoOwner(), wcmd: childB, workerPid: pidB}
	sB.owner.startSuccess()
	sB.groupStop()
	if !sB.stopped {
		t.Fatal("groupStop did not mark the authorized stop")
	}
	// The wait collects the fixture and is itself the evidence that the
	// authorized stop killed exactly this own group: death by SIGKILL.
	// (A liveness probe before reaping would see the not-yet-reaped
	// zombie and is not meaningful.)
	waitErr := childB.Wait()
	var ee *exec.ExitError
	if !errors.As(waitErr, &ee) {
		t.Fatalf("fixture B wait = %v, want *exec.ExitError from the owned-group stop", waitErr)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("fixture B exit = %v, want death by SIGKILL from the owned-group stop", waitErr)
	}

	// Fixture C: the single wait already returned -> refusal (signals
	// must never follow the wait/reap).
	//
	// F03-FD-03: the group is kept ALIVE and test-owned by a second
	// member — a /bin/sleep placed into the leader's process group before
	// the leader is waited for. The previous shape called groupStop after
	// the leader was reaped, so a mutant kill targeted a REAPED leader's
	// pgid: usually ESRCH, occasionally a SIGKILL into a reused pgid (the
	// FM review observed the stale-group kill in its container under
	// FMR-15/17c). With a live member in the group, a mutant kill hits
	// THIS test-owned live group and is observed deterministically: the
	// member is a 30-second sleep, so the clean tree stays non-terminal
	// for the whole window while a delivered SIGKILL reads terminal
	// essentially immediately. Ownership: leader and member are both
	// direct children of this test; the group was created by the
	// fixture's own Setpgid; the pgid cannot be reused while the member
	// is alive.
	readyC := filepath.Join(t.TempDir(), "c")
	childC := processFixture(t, ctx, "success", readyC)
	if err := childC.Start(); err != nil {
		t.Fatal(err)
	}
	// The success fixture exits immediately and writes no pidfile; take
	// the pid from the cmd and read the group while the child still
	// exists (a zombie keeps its pgid; after the reap it may not).
	pidC := childC.Process.Pid
	grpC, gerr := syscall.Getpgid(pidC)
	if gerr != nil || grpC != pidC {
		t.Fatalf("fixture C group %d (err %v) != pid %d: the fixture must lead its own group", grpC, gerr, pidC)
	}
	memberC := exec.Command("/bin/sleep", "30")
	memberC.Dir = t.TempDir()
	memberC.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: grpC}
	if err := memberC.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = memberC.Process.Kill()
		_ = memberC.Wait()
	})
	sC := &supSession{owner: newGoOwner(), wcmd: childC, workerPid: pidC}
	sC.owner.startSuccess()
	if err := sC.owner.beginWait(goOwnerIdentity{DirectChild: true, SoleOwner: true, OSWaitRight: true, NotAlreadyReap: true, ReuseSafe: true, CmdConsistent: true}); err != nil {
		t.Fatalf("beginWait: %v", err)
	}
	waitErrC := childC.Wait() // reaps the leader; the member keeps the group alive
	sC.owner.waitReturned(waitErrC == nil, waitErrC)
	sC.groupStop() // must refuse: the wait returned, authorization revoked
	if sC.stopped {
		t.Fatal("groupStop set the stopped latch after the single wait returned (signal-after-reap path)")
	}
	supAssertNotTerminalWithin(t, memberC.Process.Pid, 2*time.Second, "fixture C group was signaled after the single wait returned (G1 violation)")
}

// supAssertNotTerminalWithin polls the non-reaping waitid observation
// (pollGoExit: waitid WEXITED|WNOWAIT|WNOHANG) every 10 ms for the given
// window and fails the test if the pid ever reads terminal (CLD_EXITED /
// CLD_KILLED / CLD_DUMPED — a zombie reads terminal). It replaces the old
// kill(pid,0) liveness probes, which are vacuous for zombies on darwin and
// race /proc state on linux (F03-FD-03). Observation errors (e.g. EINTR)
// keep polling; only a clean terminal reading is violation evidence.
func supAssertNotTerminalWithin(t *testing.T, pid int, window time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(window)
	for {
		if terminal, err := pollGoExit(pid); err == nil && terminal {
			t.Fatalf("%s: pid %d reached a terminal state within %s (signaled or exited)", what, pid, window)
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSupWaitSupervisorCutoffStatic pins the signal-before-wait cutoff on
// the supervisor side across the whole file (F03-FD-04). The previous
// R-GS(6) rule compared call positions only inside a single function body,
// so a groupStop issued from a goroutine (FMR-20) or via a helper called
// after the wait (FMR-16) passed every tier. Three rules:
//
//   - (A) the supervisor file contains ZERO goroutine statements: the
//     supervisor's signal authority is single-threaded by construction,
//     and a `go func(){ … s.groupStop() }()` races the single wait;
//   - (B) inside every function, every direct s.groupStop() call position
//     precedes every direct s.soleWaitAndReport() call position;
//   - (C) interprocedural post-wait ban: within each block's direct
//     statement sequence, a statement calling a wait-reaching function
//     (transitive callers of soleWaitAndReport) that is not in return
//     position may not be followed by a statement calling a
//     stop-reaching function (transitive callers of groupStop). Wait
//     calls in return position are exempt: nothing follows them in flow.
//
// Documented scope: (C) classifies direct simple statements (expression,
// single-assign, single-result return); a stop hidden inside a nested
// if-block after a wait is not classified — the FM mutation set (FMR-16's
// direct helper call) and every product shape are covered; deeper hiding
// is the go/types dataflow tier's job.
func TestSupWaitSupervisorCutoffStatic(t *testing.T) {
	src, err := os.ReadFile("go_process_supervisor_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "go_process_supervisor_unix.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}

	// (A) Zero goroutine statements in the whole file (FMR-20).
	ast.Inspect(file, func(n ast.Node) bool {
		if gs, ok := n.(*ast.GoStmt); ok {
			t.Errorf("R-GS: go statement at %s: the supervisor must never spawn goroutines — a concurrent groupStop races the single wait (F03-FD-04/FMR-20)", fset.Position(gs.Pos()))
		}
		return true
	})

	// (A2) Option 2a (D3-A) — F03-FDR-03 required fix, made package-wide:
	// every scanned product file that references supSession (the supervisor
	// session type) must contain zero go statements and zero
	// time/context.AfterFunc calls, so the concurrency ban cannot be evaded
	// by moving a concurrent stop into another file of the package
	// (FDR-24's new-file goroutine). The clean tree references supSession
	// only in this file.
	allGuardFiles := parseSupGuardFiles(t, []string{"*.go", "../../cmd/stateripple/*.go", "../../internal/cli/*.go"})
	for _, gf := range allGuardFiles {
		mentionsSession := false
		ast.Inspect(gf.file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "supSession" {
				mentionsSession = true
			}
			return !mentionsSession
		})
		if !mentionsSession {
			continue
		}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.GoStmt:
				t.Errorf("R-GS2: go statement at %s in a file referencing supSession: the supervisor session must never gain concurrent actors — a concurrent groupStop races the single wait (F03-FDR-03/FDR-24)", gf.fset.Position(v.Pos()))
			case *ast.CallExpr:
				sel, ok := v.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				root, ok := sel.X.(*ast.Ident)
				if !ok || sel.Sel.Name != "AfterFunc" {
					return true
				}
				if ipath, imported := gf.imports[root.Name]; imported && (ipath == "time" || ipath == "context") {
					t.Errorf("R-GS2: %s.AfterFunc at %s in a file referencing supSession: a deferred/concurrent stop races the single wait (F03-FDR-03/FDR-22)", ipath, gf.fset.Position(v.Pos()))
				}
			}
			return true
		})
	}

	// (A3) Option 2a (D3-A) — groupStop call-site pin (F03-FDR-03 required
	// fix): groupStop may be referenced only in the supervisor file, only
	// as the Fun of a direct method call, and at exactly the seven known
	// stop statements. The FDR-21..26 shapes all either add an eighth call
	// site (defer, helper, closure) or introduce a non-call reference
	// (method value, AfterFunc argument), and any reference outside this
	// file is a stop-reachability the per-file analysis above never sees.
	const wantGroupStopCalls = 7
	directStops := 0
	for _, gf := range allGuardFiles {
		callFun := map[token.Pos]bool{}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					callFun[sel.Pos()] = true
				}
			}
			return true
		})
		ast.Inspect(gf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "groupStop" {
				return true
			}
			if filepath.Base(gf.path) != "go_process_supervisor_unix.go" {
				t.Errorf("R-GS3: groupStop referenced at %s outside go_process_supervisor_unix.go: the owned-group stop may not be reached from another file (F03-FDR-03/FDR-24)", gf.fset.Position(sel.Pos()))
				return true
			}
			if callFun[sel.Pos()] {
				directStops++
				return true
			}
			t.Errorf("R-GS3: non-call groupStop reference at %s: method values, deferred stops and closures hide the stop from the post-wait ordering analysis (F03-FDR-03/FDR-21/FDR-23/FDR-26)", gf.fset.Position(sel.Pos()))
			return true
		})
	}
	if directStops != wantGroupStopCalls {
		t.Errorf("R-GS3: direct groupStop call sites = %d, want exactly %d: the stop call-site set is pinned — any addition or removal must re-justify the ordering argument (F03-FDR-03/FDR-21/FDR-25/FDR-26)", directStops, wantGroupStopCalls)
	}

	type fnInfo struct {
		key       string
		fd        *ast.FuncDecl
		calls     []string
		directStp []token.Pos
		directWai []token.Pos
	}
	fns := map[string]*fnInfo{}
	var order []string
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		recvType := ""
		if fd.Recv != nil && len(fd.Recv.List) == 1 {
			switch e := fd.Recv.List[0].Type.(type) {
			case *ast.StarExpr:
				if id, ok := e.X.(*ast.Ident); ok {
					recvType = id.Name
				}
			case *ast.Ident:
				recvType = e.Name
			}
		}
		key := fd.Name.Name
		if recvType != "" {
			key = "(*" + recvType + ")." + fd.Name.Name
		}
		fi := &fnInfo{key: key, fd: fd}
		fns[key] = fi
		order = append(order, key)
	}
	calleeKey := func(call *ast.CallExpr) (string, bool) {
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if _, ok := fns[fun.Name]; ok {
				return fun.Name, true
			}
		case *ast.SelectorExpr:
			// The selector's method names are unique in this file, and
			// runSupervisor is a package-level function holding the
			// session in a LOCAL variable (its receiver name check would
			// never fire), so resolve by method name alone.
			if _, ok := fun.X.(*ast.Ident); ok {
				key := "(*supSession)." + fun.Sel.Name
				if _, ok := fns[key]; ok {
					return key, true
				}
			}
		}
		return "", false
	}
	for _, fi := range order {
		fn := fns[fi]
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if key, ok := calleeKey(call); ok {
				fn.calls = append(fn.calls, key)
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if _, ok := sel.X.(*ast.Ident); ok {
					switch sel.Sel.Name {
					case "groupStop":
						fn.directStp = append(fn.directStp, call.Pos())
					case "soleWaitAndReport":
						fn.directWai = append(fn.directWai, call.Pos())
					}
				}
			}
			return true
		})
	}
	// Reverse call graph and transitive caller closures.
	callers := map[string]map[string]bool{}
	for _, fi := range order {
		fn := fns[fi]
		for _, callee := range fn.calls {
			if callers[callee] == nil {
				callers[callee] = map[string]bool{}
			}
			callers[callee][fn.key] = true
		}
	}
	closure := func(roots map[string]bool) map[string]bool {
		out := map[string]bool{}
		stack := []string{}
		for k := range roots {
			out[k] = true
			stack = append(stack, k)
		}
		for len(stack) > 0 {
			k := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for c := range callers[k] {
				if !out[c] {
					out[c] = true
					stack = append(stack, c)
				}
			}
		}
		return out
	}
	waitRoots, stopRoots := map[string]bool{}, map[string]bool{}
	for _, fi := range order {
		fn := fns[fi]
		if len(fn.directWai) > 0 {
			waitRoots[fn.key] = true
		}
		if len(fn.directStp) > 0 {
			stopRoots[fn.key] = true
		}
	}
	waitingFns := closure(waitRoots)
	stopFns := closure(stopRoots)
	// The roots themselves must classify too: a direct s.groupStop() /
	// s.soleWaitAndReport() statement is a stop/wait statement.
	waitingFns["(*supSession).soleWaitAndReport"] = true
	stopFns["(*supSession).groupStop"] = true
	if len(waitRoots) == 0 || len(stopRoots) == 0 {
		t.Fatal("R-GS: cutoff analysis failed to find soleWaitAndReport/groupStop call roots in the supervisor file")
	}

	// (B)+(C) Post-wait ban. Two granularities, both block-local:
	//
	//   - direct: within each block, a direct statement calling a
	//     wait-reaching function (not in return position — nothing
	//     follows a return in flow) may not be followed by any stop
	//     call in later statements of the SAME block, at any nesting
	//     depth (a stop hidden inside a later if-block still executes
	//     after the wait);
	//   - propagated: a NON-simple statement (e.g. an if-block) whose
	//     nested blocks contain a live wait — "live" meaning the wait's
	//     own block does not end in a return, so flow can continue —
	//     counts as a wait marker in the parent block, and no later
	//     statement of the parent may contain a stop call.
	//
	// This keeps the clean product green (runSupervisor's two sibling
	// if-blocks each end in a return right after their wait) while
	// catching the FM mutation class: FMR-16's direct helper call after
	// the wait, nested stop calls after a wait, a reorder inside one
	// block, and a stop in a sibling block after a wait that did not end
	// its block's flow.
	stopCallIn := func(stmt ast.Stmt) *ast.CallExpr {
		var found *ast.CallExpr
		ast.Inspect(stmt, func(n ast.Node) bool {
			if found != nil {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if key, ok := calleeKey(call); ok && stopFns[key] {
				found = call
				return false
			}
			return true
		})
		return found
	}
	stmtCall := func(stmt ast.Stmt) (*ast.CallExpr, bool) {
		var call *ast.CallExpr
		isReturn := false
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			if c, ok := s.X.(*ast.CallExpr); ok {
				call = c
			}
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 {
				if c, ok := s.Rhs[0].(*ast.CallExpr); ok {
					call = c
				}
			}
		case *ast.ReturnStmt:
			isReturn = true
			if len(s.Results) == 1 {
				if c, ok := s.Results[0].(*ast.CallExpr); ok {
					call = c
				}
			}
		}
		return call, isReturn
	}
	callClass := func(call *ast.CallExpr) (wait, stop bool) {
		if key, ok := calleeKey(call); ok {
			return waitingFns[key], stopFns[key]
		}
		return false, false
	}
	// liveWaitIn reports whether stmt contains a wait cutoff whose
	// execution does not terminate its block (the block's last statement
	// is not a return), so flow can continue to later statements.
	liveWaitIn := func(stmt ast.Stmt) (token.Pos, bool) {
		var livePos token.Pos
		live := false
		ast.Inspect(stmt, func(n ast.Node) bool {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for _, s := range block.List {
				call, isReturn := stmtCall(s)
				if call == nil || isReturn {
					continue
				}
				w, _ := callClass(call)
				if !w {
					continue
				}
				endsFlow := false
				if len(block.List) > 0 {
					if _, ok := block.List[len(block.List)-1].(*ast.ReturnStmt); ok {
						endsFlow = true
					}
				}
				if !endsFlow {
					live = true
					livePos = call.Pos()
				}
			}
			return true
		})
		return livePos, live
	}
	for _, fi := range order {
		fn := fns[fi]
		ast.Inspect(fn.fd.Body, func(n ast.Node) bool {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for i, s := range block.List {
				var waitPos token.Pos
				isWaitMarker := false
				call, isReturn := stmtCall(s)
				if call != nil && !isReturn {
					if w, _ := callClass(call); w {
						waitPos = call.Pos()
						isWaitMarker = true
					}
				}
				if !isWaitMarker {
					if p, live := liveWaitIn(s); live {
						waitPos = p
						isWaitMarker = true
					}
				}
				if !isWaitMarker {
					continue
				}
				for j := i + 1; j < len(block.List); j++ {
					if stop := stopCallIn(block.List[j]); stop != nil {
						t.Errorf("R-GS: %s: a stop-reaching call at %s follows the wait at %s: signals must never follow the single wait/reap (F03-FD-04/FMR-16)", fn.key, fset.Position(stop.Pos()), fset.Position(waitPos))
					}
				}
			}
			return true
		})
	}
}

// TestSupWaitGroupStopCutoffOwnerRuntime is the FD-04 runtime tier. The
// owner state machine is the authority ledger groupStop consults (R-GS(2)
// pins that consultation), so the signal cutoff is exercised
// deterministically on the safe double — no fixtures, no sleeps.
func TestSupWaitGroupStopCutoffOwnerRuntime(t *testing.T) {
	allTrue := goOwnerIdentity{DirectChild: true, SoleOwner: true, OSWaitRight: true, NotAlreadyReap: true, ReuseSafe: true, CmdConsistent: true}
	newStarted := func() *goOwner {
		o := newGoOwner()
		o.startSuccess()
		return o
	}
	states := []struct {
		name  string
		setup func(o *goOwner)
		want  bool // want signalAllowed()==nil (authorized)
	}{
		{"started-authorized", func(o *goOwner) {}, true},
		{"wait-in-flight-authorized", func(o *goOwner) { _ = o.beginWait(allTrue) }, true},
		{"wait-returned-unreaped-refused", func(o *goOwner) { _ = o.beginWait(allTrue); o.waitReturned(false, nil) }, false},
		{"pre-wait-started-still-authorized", func(o *goOwner) {}, true},
		{"during-wait-authorized", func(o *goOwner) { _ = o.beginWait(allTrue) }, true},
		{"reap-confirmed-refused", func(o *goOwner) { _ = o.beginWait(allTrue); o.waitReturned(true, nil) }, false},
		{"ownership-lost-refused-sticky", func(o *goOwner) { _ = o.beginWait(allTrue); o.waitReturned(false, syscall.ECHILD) }, false},
	}
	for _, st := range states {
		t.Run(st.name, func(t *testing.T) {
			o := newStarted()
			st.setup(o)
			err := o.signalAllowed()
			if st.want && err != nil {
				t.Fatalf("signalAllowed = %v, want authorized", err)
			}
			if !st.want {
				if err == nil {
					t.Fatal("signalAllowed = nil after the wait/loss cutoff: groupStop would signal after the single wait")
				}
				if err := o.signalAllowed(); err == nil {
					t.Fatal("the cutoff is not sticky: a second probe authorized a signal")
				}
			}
		})
	}
	// Barrier variant: a concurrent prober must never observe authorization
	// once the wait has returned (happens-before via the owner mutex; the
	// race gate runs this under -race).
	t.Run("concurrent-prober-never-authorized-after-return", func(t *testing.T) {
		o := newStarted()
		ch1 := make(chan struct{})
		ch2 := make(chan struct{})
		done := make(chan struct{})
		go func() {
			_ = o.beginWait(allTrue)
			close(ch1)
			<-ch2
			o.waitReturned(false, nil)
			close(done)
		}()
		<-ch1
		if err := o.signalAllowed(); err != nil {
			t.Fatalf("signalAllowed during an admitted wait = %v, want authorized", err)
		}
		close(ch2)
		for {
			select {
			case <-done:
				if err := o.signalAllowed(); err == nil {
					t.Fatal("signalAllowed = nil after waitReturned: authorization survived the cutoff")
				}
				return
			default:
				_ = o.signalAllowed()
			}
		}
	})
}
