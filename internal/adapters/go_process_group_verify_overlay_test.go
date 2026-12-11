//go:build (darwin && !ios) || (linux && !android)

package adapters

// This file holds the v5 regressions for the supervisor's group
// verification branch. Everything here is test code. The overlaid
// supervisor binary used by the dynamic tests is built from a temporary
// copy of the product source that differs by two one-line calls into a
// hook file that exists only inside the test build; the product sources
// in the repository are never changed.

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const supervisorSourceName = "go_process_supervisor_unix.go"

// overlayExitBound bounds the exit of the overlaid supervisor after its
// FATAL frame was sent.
const overlayExitBound = 5 * time.Second

// overlayHookSource is added to the overlaid test binary as the virtual
// package file zz_sr_overlay_hook.go.
//
// srTestParkBeforeVerify parks the supervisor right after the worker
// started and before ANY verification code runs. srTestHoldBeforeFatal
// holds the supervisor right before the group verification branch
// returns its fatal exit, so the test can observe the branch's effects
// while the supervisor is still alive. Neither hook writes to stderr or
// to the status pipe, and neither ever sends a frame: an expired hold
// ends the process without the FATAL and leaves its marker behind.
const overlayHookSource = `package adapters

import (
	"os"
	"strconv"
	"time"
)

// srTestPark parks before the worker group verification.
func srTestParkBeforeVerify(s *supSession) {
	deadline := time.Now().Add(10 * time.Second)
	switch os.Getenv("SR_TEST_PARK_MODE") {
	case "":
		return
	case "exit-pending":
		for {
			pending, perr := pollGoExit(s.workerPid)
			if perr != nil {
				os.Exit(95)
			}
			if pending {
				return
			}
			if time.Now().After(deadline) {
				os.Exit(95)
			}
			time.Sleep(time.Millisecond)
		}
	case "file":
		for {
			if _, err := os.Stat(os.Getenv("SR_TEST_PARK_UNTIL")); err == nil {
				return
			}
			if time.Now().After(deadline) {
				os.Exit(95)
			}
			time.Sleep(time.Millisecond)
		}
	default:
		os.Exit(94)
	}
}

// srTestHold holds before the fatal exit until the test releases it.
func srTestHoldBeforeFatal() {
	holding := os.Getenv("SR_TEST_FATAL_HOLDING")
	release := os.Getenv("SR_TEST_FATAL_RELEASE")
	if holding == "" || release == "" {
		os.Exit(96)
	}
	limit := 60 * time.Second
	if raw := os.Getenv("SR_TEST_FATAL_HOLD_MAX_MS"); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < 1 || ms > 300000 {
			os.Exit(96)
		}
		limit = time.Duration(ms) * time.Millisecond
	}
	// The marker appears atomically with its final content, so a reader
	// never sees a half-written marker.
	staging := holding + ".staging"
	if err := os.WriteFile(staging, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(96)
	}
	if err := os.Rename(staging, holding); err != nil {
		os.Exit(96)
	}
	deadline := time.Now().Add(limit)
	for {
		if _, err := os.Stat(release); err == nil {
			break
		}
		if time.Now().After(deadline) {
			// An unreleased hold never turns into the FATAL: the marker
			// stays behind as evidence that the hold was abandoned.
			os.Exit(97)
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Removing the marker is the last act before the FATAL.
	if err := os.Remove(holding); err != nil {
		os.Exit(96)
	}
}
`

type holdState int

const (
	holdReached holdState = iota
	holdSupervisorExited
	holdTimeout
)

// awaitHold waits, within budget, for the overlaid supervisor to write
// its hold marker. A marker written by another process is never used as
// evidence. The supervisor is observed without reaping it (waitid with
// WNOWAIT), so the harness keeps its single Wait.
func (rs *rawSup) awaitHold(t *testing.T, holding string, budget time.Duration) holdState {
	t.Helper()
	want := strconv.Itoa(rs.cmd.Process.Pid)
	deadline := time.Now().Add(budget)
	for {
		if data, err := os.ReadFile(holding); err == nil {
			if got := strings.TrimSpace(string(data)); got != want {
				t.Fatalf("hold marker %s holds pid %q, want the supervisor pid %s: a stale or foreign marker is never used as evidence", holding, got, want)
			}
			return holdReached
		}
		if terminal, perr := pollGoExit(rs.cmd.Process.Pid); perr == nil && terminal {
			return holdSupervisorExited
		}
		if time.Now().After(deadline) {
			return holdTimeout
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// it with the hub together with its process handle: the hub ends it through
// that handle, never through a signal to a number.
func startFixtureBystander(t *testing.T, h *fixtureHub, ready string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGoProcessFixture$")
	cmd.Env = append(os.Environ(), "STATERIPPLE_PROCESS_FIXTURE=block", "STATERIPPLE_PROCESS_READY="+ready, "STATERIPPLE_PROCESS_LIFETIME=60")
	cmd.Env = append(cmd.Env, h.env("bystander")...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.launch(fixtureLaunch{role: "bystander", handle: cmd, pidfile: ready})
	return cmd
}

// wrongPgidViolations lists the safety conditions broken while the supervisor
// holds before its FATAL on the wrong-PGID path. Liveness rests on two
// independent sources: the pidfile lock a fixture holds until it exits and the
// control connection it answers on. A process entry proves the worker was not
// reaped.
func wrongPgidViolations(h *fixtureHub, ready, childReady, bystanderReady string) []string {
	var out []string
	worker, _, err := readPidfile(ready)
	if err != nil {
		return []string{fmt.Sprintf("worker pidfile %s is unreadable: %v", ready, err)}
	}
	if processEntryExists(worker) {
		out = append(out, fmt.Sprintf("worker %d was not reaped by the supervisor: its process entry still exists", worker))
	}
	member, group, err := readPidfile(childReady)
	if err != nil {
		out = append(out, fmt.Sprintf("group member pidfile %s is unreadable: %v", childReady, err))
	} else {
		alive, known := fixtureAlive(childReady)
		if link, ok := h.link("child", 0); ok && !link.exited() {
			alive, known = true, true
		}
		switch {
		case !known:
			out = append(out, fmt.Sprintf("group member %d (group %d) liveness is unknown", member, group))
		case alive:
			out = append(out, fmt.Sprintf("group member %d is still alive: the owned group %d was not stopped", member, group))
		}
	}
	bystander, bystanderGroup, err := readPidfile(bystanderReady)
	if err != nil {
		out = append(out, fmt.Sprintf("bystander pidfile %s is unreadable: %v", bystanderReady, err))
	} else {
		alive, known := fixtureAlive(bystanderReady)
		running := alive && known
		link, ok := h.link("bystander", 0)
		if !ok {
			running = false
		} else {
			running = running && !link.exited() && link.ping(300*time.Millisecond)
		}
		if !running {
			out = append(out, fmt.Sprintf("bystander %d (group %d), which the product does not own, was affected", bystander, bystanderGroup))
		}
	}
	return out
}

// readMovedFile reads the record the worker writes after joining the
// bystander's group: its pid and the group it moved to.
func readMovedFile(t *testing.T, path string) (pid, target int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the worker did not record its move (%s): %v", path, err)
	}
	if _, err := fmt.Sscanf(string(data), "%d %d", &pid, &target); err != nil {
		t.Fatalf("the worker's move record %q is malformed: %v", data, err)
	}
	return pid, target
}

// managedResidue lists the fixtures the product had to end and did not. The
// bystander is the test's own child and must survive, so it is not listed.
func managedResidue(h *fixtureHub, ready, childReady string) []string {
	out := fixtureResidue(ready, childReady)
	for _, role := range []string{"worker", "child"} {
		if link, ok := h.link(role, 0); ok && !link.exited() {
			out = append(out, role+" still holds its control connection")
		}
	}
	return out
}

type holdPaths struct{ holding, release string }

// wrongPgidScenario runs the wrong-PGID scenario up to the supervisor's hold.
// The worker has joined the bystander's group while its child stays in the
// owned group; the overlaid supervisor parks until the test has verified every
// identity, and the real verification branch then runs. The hub cleanup is
// registered before anything is waited for, so started fixtures are managed
// even when a readiness wait fails.
func wrongPgidScenario(t *testing.T, extraEnv ...string) (rs *rawSup, paths holdPaths, state holdState, violations []string, finish func()) {
	t.Helper()
	rawSupervisorBinary = buildOverlaidSupervisor(t)
	t.Cleanup(func() { rawSupervisorBinary = "" })
	dir := t.TempDir()
	ready := filepath.Join(dir, "worker")
	childReady := ready + ".child"
	bystanderReady := filepath.Join(dir, "bystander")
	holding := filepath.Join(dir, "holding")
	release := filepath.Join(dir, "release")
	verified := filepath.Join(dir, "verified")
	for _, path := range []string{holding, release, verified} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("stale file %s from an earlier run would be taken as evidence", path)
		}
	}
	h := startFixtureHub(t)
	h.track("worker", ready)
	h.track("child", childReady)
	var supervisor *rawSup
	t.Cleanup(func() { h.cleanup(t, supervisor, release) })
	bystander := startFixtureBystander(t, h, bystanderReady)
	bypid, bygroup := readyProcess(t, bystanderReady)
	if bypid != bystander.Process.Pid || bygroup != bypid {
		t.Fatalf("bystander pid %d group %d is not the group leader the test started (pid %d)", bypid, bygroup, bystander.Process.Pid)
	}
	var stderr bytes.Buffer
	env := append([]string{"SR_TEST_PARK_MODE=file", "SR_TEST_PARK_UNTIL=" + verified, "SR_TEST_FATAL_HOLDING=" + holding, "SR_TEST_FATAL_RELEASE=" + release, "STATERIPPLE_MOVE_TO_PGID=" + strconv.Itoa(bygroup)}, extraEnv...)
	// The worker's environment comes from the worker config, not from the
	// supervisor's: the target group and the control channel go there too.
	cfg := fixtureWorkerConfig(t, "tree-ready-moved", ready)
	cfg.Env = append(cfg.Env, "STATERIPPLE_MOVE_TO_PGID="+strconv.Itoa(bygroup))
	cfg.Env = append(cfg.Env, h.env("worker")...)
	rs = startRawSupervisorOpt(t, cfg, env, nil, &stderr)
	supervisor = rs
	// The harness cleanup runs before the hub cleanup: it must release a
	// held supervisor first, so that the supervisor finishes its own stop
	// and wait instead of being ended through the process handle.
	rs.releaseOnTeardown(release)
	finish = func() {
		if stderr.Len() != 0 {
			t.Errorf("supervisor wrote to stderr: %q", stderr.String())
		}
		if residue := managedResidue(h, ready, childReady); len(residue) != 0 {
			t.Errorf("fixtures survived the scenario:\n%s", strings.Join(residue, "\n"))
		}
	}
	rs.expectStatSeq(t, statReady, 1, 5*time.Second)
	rs.sendCtrl(t, ctrlStart, false)
	worker, origGroup := readyProcess(t, ready)
	if worker != origGroup {
		t.Fatalf("worker pid %d is not the leader of its original group %d", worker, origGroup)
	}
	child, childGroup := readyProcess(t, childReady)
	if childGroup != worker {
		t.Fatalf("group member %d runs in group %d, want the worker's original group %d", child, childGroup, worker)
	}
	movedPid, movedGroup := readMovedFile(t, ready+".moved")
	// Identity is established from three sources before the verification is
	// allowed to run: the launch record, the hello line of the control
	// connection, and the lock-held pidfile each fixture wrote.
	wlink, ok := h.link("worker", reapBound)
	if !ok || wlink.exited() || !h.pidfileMatches(wlink, ready) {
		t.Fatalf("the worker did not identify itself over the control channel (link %v, pidfile match %v)", ok, ok && h.pidfileMatches(wlink, ready))
	}
	clink, ok := h.link("child", reapBound)
	if !ok || clink.exited() || !h.pidfileMatches(clink, childReady) {
		t.Fatalf("the group member did not identify itself over the control channel (link %v)", ok)
	}
	blink, ok := h.link("bystander", reapBound)
	if !ok || blink.exited() {
		t.Fatalf("the bystander did not identify itself over the control channel (link %v)", ok)
	}
	for _, path := range []string{ready, childReady, bystanderReady} {
		if alive, known := fixtureAlive(path); !known || !alive {
			t.Fatalf("fixture %s is not provably alive before the verification (alive %v, known %v)", path, alive, known)
		}
	}
	if movedPid != worker || movedGroup != bygroup || bygroup == worker || bypid == worker {
		t.Fatalf("move record (pid %d group %d) does not describe worker %d joining the bystander group %d", movedPid, movedGroup, worker, bygroup)
	}
	if pgid, err := syscall.Getpgid(worker); err != nil || pgid != bygroup {
		t.Fatalf("worker %d runs in group %d, want the bystander group %d (%v)", worker, pgid, bygroup, err)
	}
	if pgid, err := syscall.Getpgid(child); err != nil || pgid != worker {
		t.Fatalf("group member %d runs in group %d, want the worker's original group %d (%v)", child, pgid, worker, err)
	}
	if pgid, err := syscall.Getpgid(bypid); err != nil || pgid != bygroup {
		t.Fatalf("bystander %d runs in group %d, want %d (%v)", bypid, pgid, bygroup, err)
	}
	if err := os.WriteFile(verified, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	state = rs.awaitHold(t, holding, reapBound)
	if terminal, _ := pollGoExit(rs.cmd.Process.Pid); terminal {
		state = holdSupervisorExited
	}
	violations = wrongPgidViolations(h, ready, childReady, bystanderReady)
	return rs, holdPaths{holding: holding, release: release}, state, violations, finish
}

// TestSupervisorRawGroupVerifyWrongPgidStopsOwnedGroupAndReaps drives
// the real branch on both platforms: the owned group is stopped, the
// worker is reaped by the live supervisor, the group the worker moved to
// is left alone, and the FATAL keeps its sequence, cause and exit.
func TestSupervisorRawGroupVerifyWrongPgidStopsOwnedGroupAndReaps(t *testing.T) {
	rs, paths, state, violations, finish := wrongPgidScenario(t)
	if state != holdReached {
		violations = append([]string{fmt.Sprintf("the supervisor did not reach its hold before the FATAL (state %d): stop and wait were skipped, ran conditionally, or the branch was bypassed", state)}, violations...)
	}
	if len(violations) != 0 {
		// On a failure the hold is released as well, so that the
		// supervisor ends by itself whenever it reaches the hold; the
		// fixtures are then reaped by the cleanup the scenario registered.
		_ = os.WriteFile(paths.release, []byte("1"), 0o600)
		t.Fatalf("group verification with a wrong PGID broke its safety conditions:\n\t%s", strings.Join(violations, "\n\t"))
	}
	if terminal, _ := pollGoExit(rs.cmd.Process.Pid); terminal {
		t.Fatalf("supervisor exited while it was holding its FATAL")
	}
	if err := os.WriteFile(paths.release, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	rs.expectFatal(t, 2, goCauseInternal, 0)
	if code := rs.exitCodeWithin(t, overlayExitBound); code != 126 {
		t.Fatalf("supervisor exited with %d, want its fatal exit status 126", code)
	}
	if _, err := os.Stat(paths.holding); !os.IsNotExist(err) {
		t.Fatalf("hold marker outlived the supervisor: %s", paths.holding)
	}
	finish()
}

// TestSupervisorOverlayHoldNeverExpiresIntoFatal proves that a hold the
// test never releases cannot turn into a FATAL: the supervisor ends with
// the hold's own exit status, sends no frame, and leaves its marker. The
// worker was reaped and the owned group stopped before the hold, so the
// fixtures leave no residue either.
func TestSupervisorOverlayHoldNeverExpiresIntoFatal(t *testing.T) {
	rs, paths, state, violations, finish := wrongPgidScenario(t, "SR_TEST_FATAL_HOLD_MAX_MS=2000")
	if state != holdReached {
		violations = append([]string{fmt.Sprintf("the supervisor did not reach its hold before the FATAL (state %d)", state)}, violations...)
	}
	if len(violations) != 0 {
		t.Fatalf("group verification with a wrong PGID broke its safety conditions before the hold:\n\t%s", strings.Join(violations, "\n\t"))
	}
	if code := rs.exitCodeWithin(t, overlayExitBound); code != 97 {
		t.Fatalf("supervisor exited with %d, want the hold's own exit status 97: an unreleased hold must not end in a FATAL", code)
	}
	// The status pipe must end clean: no frame, no fragment, no stray byte.
	if err := rs.statR.SetReadDeadline(time.Now().Add(overlayExitBound)); err != nil {
		t.Fatal(err)
	}
	status, err := io.ReadAll(rs.statR)
	// io.ReadAll reports a clean end as a nil error.
	if err != nil {
		t.Fatalf("status pipe did not reach EOF within %s after exit 97 (read %d bytes): %v", overlayExitBound, len(status), err)
	}
	if len(status) != 0 || len(rs.statBuf) != 0 {
		t.Fatalf("supervisor wrote status bytes although its hold was never released: %q", status)
	}
	data, err := os.ReadFile(paths.holding)
	if err != nil {
		t.Fatalf("hold marker was removed although the hold was never released: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != strconv.Itoa(rs.cmd.Process.Pid) {
		t.Fatalf("hold marker holds pid %q, want the supervisor pid %d", got, rs.cmd.Process.Pid)
	}
	if err := os.Remove(paths.holding); err != nil {
		t.Fatal(err)
	}
	finish()
}

func overlayNodeText(fset *token.FileSet, node ast.Node) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, node); err != nil {
		return "<print error: " + err.Error() + ">"
	}
	return strings.Join(strings.Fields(buf.String()), " ")
}

func isPackageSelector(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg && ident.Obj == nil
}

func callsMethod(expr ast.Expr, receiver, method string) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == receiver
}

var groupVerifyLeadIn = []string{
	"s.owner.startSuccess()",
	"s.wcmd = wcmd",
	"s.workerPid = wcmd.Process.Pid",
	"goSupWorkers.Add(1)",
}

var groupVerifyBranch = []string{
	"s.groupStop()",
	"s.soleWaitAndReport()",
	"errno := 0",
	"if gerr != nil { errno = int(errnoOf(gerr)) }",
	"return s.fatalExit(goCauseInternal, errno)",
}

// groupVerifyViolations inspects the supervisor source: the worker start
// and the group verification are consecutive top-level statements of
// runSupervisor, syscall.Getpgid is used exactly once, and the branch
// stops, waits once and returns its fatal exit unconditionally and in
// that order. Only direct statements of runSupervisor count, so code in
// a closure, a nested block or an unreachable branch gives no guarantee.
func groupVerifyViolations(src []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, supervisorSourceName, src, 0)
	if err != nil {
		return []string{"parse error: " + err.Error()}
	}
	var violations []string
	fail := func(format string, args ...interface{}) {
		violations = append(violations, fmt.Sprintf(format, args...))
	}
	uses := 0
	ast.Inspect(file, func(node ast.Node) bool {
		if isPackageSelector(node2Expr(node), "syscall", "Getpgid") {
			uses++
		}
		return true
	})
	if uses != 1 {
		fail("syscall.Getpgid is used %d times, want exactly once", uses)
	}
	var run *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "runSupervisor" && fn.Body != nil {
			run = fn
		}
	}
	if run == nil {
		fail("runSupervisor was not found")
		return violations
	}
	verifyAt := -1
	for i, stmt := range run.Body.List {
		branch, ok := stmt.(*ast.IfStmt)
		if !ok || branch.Init == nil {
			continue
		}
		refers := false
		ast.Inspect(branch.Init, func(node ast.Node) bool {
			if isPackageSelector(node2Expr(node), "syscall", "Getpgid") {
				refers = true
			}
			return true
		})
		if !refers {
			continue
		}
		if verifyAt != -1 {
			fail("runSupervisor has more than one top-level statement that refers to syscall.Getpgid")
		}
		verifyAt = i
	}
	if verifyAt == -1 {
		fail("runSupervisor has no top-level group verification statement")
		return violations
	}
	branch := run.Body.List[verifyAt].(*ast.IfStmt)
	first := verifyAt - len(groupVerifyLeadIn)
	if first < 0 {
		fail("the group verification is not preceded by the worker start")
		return violations
	}
	for k, want := range groupVerifyLeadIn {
		if got := overlayNodeText(fset, run.Body.List[first+k]); got != want {
			fail("statement %d before the group verification is %q, want %q", len(groupVerifyLeadIn)-k, got, want)
		}
	}
	if first == 0 {
		fail("the worker start before the group verification is missing")
	} else if start, ok := run.Body.List[first-1].(*ast.IfStmt); !ok || start.Init == nil {
		fail("the worker start before the group verification is missing")
	} else if assign, ok := start.Init.(*ast.AssignStmt); !ok || len(assign.Rhs) != 1 || !callsMethod(assign.Rhs[0], "wcmd", "Start") {
		fail("the worker start before the group verification is missing")
	}
	init, ok := branch.Init.(*ast.AssignStmt)
	if !ok || init.Tok != token.DEFINE || len(init.Lhs) != 2 || len(init.Rhs) != 1 {
		fail("the group verification must start with: pgid, gerr := syscall.Getpgid(s.workerPid)")
	} else {
		left, okL := init.Lhs[0].(*ast.Ident)
		right, okR := init.Lhs[1].(*ast.Ident)
		call, okC := init.Rhs[0].(*ast.CallExpr)
		if !okL || !okR || left.Name != "pgid" || right.Name != "gerr" || !okC || !isPackageSelector(call.Fun, "syscall", "Getpgid") || len(call.Args) != 1 || overlayNodeText(fset, call.Args[0]) != "s.workerPid" {
			fail("the group verification must start with: pgid, gerr := syscall.Getpgid(s.workerPid)")
		}
	}
	if branch.Else != nil {
		fail("the group verification must not have an else branch")
	}
	if got := overlayNodeText(fset, branch.Cond); got != "gerr != nil || pgid != s.workerPid" {
		fail("the group verification condition is %q, want %q", got, "gerr != nil || pgid != s.workerPid")
	}
	if len(branch.Body.List) != len(groupVerifyBranch) {
		fail("the group verification branch has %d statements, want %d", len(branch.Body.List), len(groupVerifyBranch))
	} else {
		for k, want := range groupVerifyBranch {
			if got := overlayNodeText(fset, branch.Body.List[k]); got != want {
				fail("group verification statement %d is %q, want %q: the stop and the single wait must be unconditional and in this order", k+1, got, want)
			}
		}
	}
	return violations
}

func node2Expr(node ast.Node) ast.Expr {
	expr, _ := node.(ast.Expr)
	return expr
}

func TestSupervisorGroupVerifyGuardRejectsMutants(t *testing.T) {
	src, err := os.ReadFile(supervisorSourceName)
	if err != nil {
		t.Fatal(err)
	}
	if violations := groupVerifyViolations(src); len(violations) != 0 {
		t.Fatalf("the real supervisor source must satisfy the guard first:\n\t%s", strings.Join(violations, "\n\t"))
	}
	anchor := "\tif pgid, gerr := syscall.Getpgid(s.workerPid); gerr != nil || pgid != s.workerPid {\n"
	// head is unique in the file: the same stop/wait pair also exists in
	// another function, so every branch mutation is anchored at the head.
	head := anchor + "\t\t// Group verification failed: stop what we own, wait once, fail.\n"
	stop := "\t\ts.groupStop()\n"
	wait := "\t\ts.soleWaitAndReport()\n"
	stopWait := head + stop + wait
	ret := "\t\treturn s.fatalExit(goCauseInternal, errno)\n"
	add := "\tgoSupWorkers.Add(1)\n"
	alias := "\tgetpgid := syscall.Getpgid\n\tif actual, err := getpgid(s.workerPid); err == nil && actual != s.workerPid {\n\t\treturn s.fatalExit(goCauseInternal, 0)\n\t}\n"
	type step struct{ old, new string }
	cases := []struct {
		name  string
		steps []step
	}{
		{"alias-early-return", []step{{anchor, alias + anchor}}},
		{"statement-after-worker-start", []step{{add, add + "\t_ = s.workerPid\n"}}},
		{"stop-removed", []step{{stopWait, head + wait}}},
		{"wait-removed", []step{{stopWait, head + stop}}},
		{"wait-conditional", []step{{stopWait, head + stop + "\t\tif gerr == nil {\n" + wait + "\t\t}\n"}}},
		{"wait-in-closure", []step{{stopWait, head + stop + "\t\t_ = func() { s.soleWaitAndReport() }\n"}}},
		{"statement-after-return", []step{{ret, ret + wait}}},
		{"getpgid-elsewhere", []step{{ret + "\t}\n", ret + "\t}\n\t_ = syscall.Getpgid(0)\n"}}},
		{"getpgid-other-pid", []step{{"syscall.Getpgid(s.workerPid)", "syscall.Getpgid(wcmd.Process.Pid)"}}},
		{"branch-nested-in-dead-condition", []step{{anchor, "\tif true {\n" + anchor}, {ret + "\t}\n", ret + "\t}\n\t}\n"}}},
		{"else-branch", []step{{ret + "\t}\n", ret + "\t} else {\n\t}\n"}}},
		{"stop-after-wait", []step{{stopWait, head + wait + stop}}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mutated := string(src)
			for _, s := range tc.steps {
				if count := strings.Count(mutated, s.old); count != 1 {
					t.Fatalf("anchor %q found %d times, want once", s.old, count)
				}
				mutated = strings.Replace(mutated, s.old, s.new, 1)
			}
			violations := groupVerifyViolations([]byte(mutated))
			if len(violations) == 0 {
				t.Fatalf("the guard accepted mutant %s", tc.name)
			}
			t.Logf("rejected: %s", strings.Join(violations, " | "))
		})
	}
}

func unparen(expr ast.Expr) ast.Expr {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}

func isIntLiteral(expr ast.Expr, value string) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == value
}

func writesStdPath(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	path := strings.Trim(lit.Value, "\"")
	for _, prefix := range []string{"/dev/stderr", "/dev/stdout", "/dev/fd/", "/proc/self/fd/"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// Go integer spelling (2, 0x2, 0o2, 0b10, with or without parentheses) or the
// syscall.Stdout / syscall.Stderr constants.
func isStdDescriptor(expr ast.Expr) bool {
	if isPackageSelector(expr, "syscall", "Stdout") || isPackageSelector(expr, "syscall", "Stderr") {
		return true
	}
	lit, ok := unparen(expr).(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return false
	}
	value, err := strconv.ParseUint(strings.ReplaceAll(lit.Value, "_", ""), 0, 64)
	return err == nil && (value == 1 || value == 2)
}

// stderrViolations reports every write path to the supervisor's stderr
// or stdout that a reader of this one file can see. The supervisor's
// stdout is its status pipe, so both are protected. Only the body of
// RunSupervisorRole (the activation path before any pipe is verified)
// may write. Not covered by this check: writers obtained outside this
// file or before the supervisor role starts, raw syscalls, and helpers
// defined in other files.
func stderrViolations(src []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, supervisorSourceName, src, 0)
	if err != nil {
		return []string{"parse error: " + err.Error()}
	}
	var violations []string
	fail := func(node ast.Node, format string, args ...interface{}) {
		violations = append(violations, fmt.Sprintf("%s: %s", fset.Position(node.Pos()), fmt.Sprintf(format, args...)))
	}
	ast.Inspect(file, func(node ast.Node) bool {
		if fn, ok := node.(*ast.FuncDecl); ok && fn.Name.Name == "RunSupervisorRole" {
			return false
		}
		switch x := node.(type) {
		case *ast.ImportSpec:
			path := strings.Trim(x.Path.Value, "\"")
			if path == "log" || path == "log/slog" {
				fail(x, "import %s writes to stderr", path)
			}
		case *ast.SelectorExpr:
			if isPackageSelector(x, "os", "Stderr") || isPackageSelector(x, "os", "Stdout") {
				fail(x, "uses %s", overlayNodeText(fset, x))
			} else if isPackageSelector(x, "syscall", "Stdout") || isPackageSelector(x, "syscall", "Stderr") {
				fail(x, "uses %s", overlayNodeText(fset, x))
			} else if x.Sel.Name == "Stderr" || x.Sel.Name == "Stdout" {
				fail(x, "uses %s", overlayNodeText(fset, x))
			} else if ident, ok := x.X.(*ast.Ident); ok && (ident.Name == "log" || ident.Name == "slog") && ident.Obj == nil {
				fail(x, "calls %s", overlayNodeText(fset, x))
			}
		case *ast.CallExpr:
			fun := unparen(x.Fun)
			if ident, ok := fun.(*ast.Ident); ok && ident.Obj == nil {
				switch ident.Name {
				case "print", "println", "panic":
					fail(x, "calls the built-in %s", ident.Name)
				}
				return true
			}
			sel, ok := fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Obj != nil || len(x.Args) == 0 {
				return true
			}
			if pkg.Name == "fmt" && (sel.Sel.Name == "Fprint" || sel.Sel.Name == "Fprintf" || sel.Sel.Name == "Fprintln") {
				fail(x, "calls %s", overlayNodeText(fset, x.Fun))
				return true
			}
			if pkg.Name == "os" && sel.Sel.Name == "NewFile" && isStdDescriptor(x.Args[0]) {
				fail(x, "wraps descriptor %s", overlayNodeText(fset, x.Args[0]))
				return true
			}
			if pkg.Name == "os" && (sel.Sel.Name == "OpenFile" || sel.Sel.Name == "Open" || sel.Sel.Name == "Create") && writesStdPath(x.Args[0]) {
				fail(x, "opens %s", overlayNodeText(fset, x.Args[0]))
				return true
			}
			if pkg.Name == "syscall" && (sel.Sel.Name == "Write" || sel.Sel.Name == "Writev" || sel.Sel.Name == "Pwrite") && isStdDescriptor(x.Args[0]) {
				fail(x, "writes to descriptor %s", overlayNodeText(fset, x.Args[0]))
			}
		}
		return true
	})
	return violations
}

func TestSupervisorStderrGuardRejectsMutants(t *testing.T) {
	src, err := os.ReadFile(supervisorSourceName)
	if err != nil {
		t.Fatal(err)
	}
	if violations := stderrViolations(src); len(violations) != 0 {
		t.Fatalf("the real supervisor source must satisfy the guard first:\n\t%s", strings.Join(violations, "\n\t"))
	}
	fatalStatStart := "func (s *supSession) fatalStat(cause string, errno int) {\n"
	intoFatalStat := func(lines string) string {
		if count := strings.Count(string(src), fatalStatStart); count != 1 {
			t.Fatalf("anchor found %d times, want once", count)
		}
		return strings.Replace(string(src), fatalStatStart, fatalStatStart+lines, 1)
	}
	rejected := []struct {
		name  string
		lines string
	}{
		{"fmt-to-stderr", "\t\tfmt.Fprintln(os.Stderr, \"fatal\")\n"},
		{"println", "\t\tprintln(\"fatal\")\n"},
		{"parenthesised-println", "\t\t(println)(\"fatal\")\n"},
		{"print", "\t\tprint(\"fatal\")\n"},
		{"panic", "\t\tpanic(\"fatal\")\n"},
		{"write-to-fd-2", "\t\t_, _ = syscall.Write(2, []byte(\"fatal\"))\n"},
		{"stdout-write", "\t\t_, _ = os.Stdout.Write([]byte(\"x\"))\n"},
		{"open-dev-stderr", "\t\t_, _ = os.OpenFile(\"/dev/stderr\", os.O_WRONLY, 0)\n"},
		{"newfile-fd-2", "\t\t_ = os.NewFile(2, \"stderr\")\n"},
	}
	for _, tc := range rejected {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			violations := stderrViolations([]byte(intoFatalStat(tc.lines)))
			if len(violations) == 0 {
				t.Fatalf("the guard accepted mutant %s", tc.name)
			}
			t.Logf("rejected: %s", strings.Join(violations, " | "))
		})
	}
	t.Run("log-package", func(t *testing.T) {
		if count := strings.Count(string(src), "import (\n\t\"errors\"\n"); count != 1 {
			t.Fatalf("import anchor found %d times, want once", count)
		}
		mutated := strings.Replace(intoFatalStat("\t\tlog.Print(\"x\")\n"), "import (\n\t\"errors\"\n", "import (\n\t\"errors\"\n\t\"log\"\n", 1)
		if violations := stderrViolations([]byte(mutated)); len(violations) == 0 {
			t.Fatalf("the guard accepted the log package")
		}
	})
	t.Run("package-level-stderr", func(t *testing.T) {
		violations := stderrViolations([]byte(string(src) + "\nvar srDiag = os.Stderr\n"))
		if len(violations) == 0 {
			t.Fatalf("the guard accepted a package-level os.Stderr")
		}
	})
	allowed := []struct {
		name  string
		lines string
	}{
		{"base", ""},
		{"comment", "\t\t// os.Stderr is not used here\n"},
		{"sprintf", "\t\t_ = fmt.Sprintf(\"%d\", errno)\n"},
		{"declared-local-named-println", "\t\tprintln := 1\n\t\t_ = println\n"},
	}
	for _, tc := range allowed {
		tc := tc
		t.Run("allowed-"+tc.name, func(t *testing.T) {
			if violations := stderrViolations([]byte(intoFatalStat(tc.lines))); len(violations) != 0 {
				t.Fatalf("the guard rejected harmless code: %s", strings.Join(violations, " | "))
			}
		})
	}
}

// TestSupervisorStderrGuardRejectsDescriptorSpellings checks that the stderr
// guard recognises the standard descriptors in every Go integer spelling.
func TestSupervisorStderrGuardRejectsDescriptorSpellings(t *testing.T) {
	src, err := os.ReadFile(supervisorSourceName)
	if err != nil {
		t.Fatal(err)
	}
	if len(stderrViolations(src)) != 0 {
		t.Fatalf("the product source itself has stderr violations: %v", stderrViolations(src))
	}
	const anchor = "func (s *supSession) fatalStat(cause string, errno int) {\n"
	if bytes.Count(src, []byte(anchor)) != 1 {
		t.Fatalf("fatalStat anchor found %d times, want 1", bytes.Count(src, []byte(anchor)))
	}
	for _, arg := range []string{"(0x2)", "0o2", "0b10", "0x1", "0X2", "(2)", "0b01"} {
		mutant := bytes.Replace(src, []byte(anchor), []byte(anchor+"\t\t_, _ = syscall.Write("+arg+", []byte(\"fatal\"))\n"), 1)
		if len(stderrViolations(mutant)) == 0 {
			t.Fatalf("a write to descriptor %s in fatalStat was not reported", arg)
		}
	}
}
