#!/usr/bin/env python3
"""Option 2a O2A-03 event-integrity remediation mutation harness (v6) — STATIC TIER ONLY.

v6 (F03-O2A03-INDEP5-01): EVENT IDENTITY & LIFECYCLE, minimal diff over v5.
The three audited false-DETECTED counterexamples are closed by keying
events on (Package, Test) and enforcing unique terminal states:

  * EID-01 mixed/duplicate terminals: a required test's terminals are
    counted COMBINED across pass/fail/skip — exactly ONE terminal per
    required test (fail→pass, pass→fail, skip→pass, fail→fail, pass→pass
    are all EVENT_LIFECYCLE_INVALID; detection forbidden).
  * EID-02 foreign package terminal: package-level terminals are tracked
    PER PACKAGE; the TARGET package must own exactly one terminal; a
    foreign package's terminal never substitutes (and the target's
    terminal must agree with the process rc).
  * EID-03 foreign child terminal: child events count only when their
    Package is the target package; a same-name child terminal from
    another package never completes a target-package child run.

Legitimate Go streams remain accepted: pause/cont are not terminals;
`start` is package-level non-terminal; unrelated tests (other parents,
other packages) are recorded but never gate; a foreign package's complete
lifecycle alongside a complete target lifecycle is valid.

Everything else (Stages 1-4 contracts, manifest, platform preflight,
static-tier-only safety) is unchanged from v5.

Usage: mutate-o2a-v6.py <staged-src> <log> <json> [name-regex]
Env:   O2A_GO, O2A_GOOS
"""

import json, os, re, subprocess, sys, time

SRC, LOG, JSONP = sys.argv[1], sys.argv[2], sys.argv[3]
SEL = re.compile(sys.argv[4]) if len(sys.argv) > 4 else None
GO = os.environ.get("O2A_GO", "go")
GOOS = os.environ.get("O2A_GOOS", "darwin" if os.uname().sysname == "Darwin" else "linux")
A = "internal/adapters/"
U = A + "go_process_unix.go"
SUP = A + "go_process_supervisor_unix.go"
LIN = A + "go_process_linux.go"
DAR = A + "go_process_darwin.go"
STATIC = "^(TestSupWait.*Static|TestSupervisorMirrorCoreLimitStatic)$"
# Stage 2 — the exact mandatory test set for the Option 2a static tier
# (pinned from the existing contract: the STATIC pattern's seven top-level
# tests of internal/adapters, as run in every prior round's evidence and
# the audit's replay fixtures). A run is valid only if THIS exact set ran.
REQUIRED_TESTS = (
    "TestSupWaitSequentialStatic",
    "TestSupWaitPackageWideStatic",
    "TestSupWaitOwnershipStatic",
    "TestSupWaitR6ReachabilityStatic",
    "TestSupWaitGroupStopAuthStatic",
    "TestSupWaitSupervisorCutoffStatic",
    "TestSupervisorMirrorCoreLimitStatic",
)
REQUIRED_PKG = "github.com/cottondesu/stateripple/internal/adapters"
WAIT_END = '\twaitTrace("wait")\n\treturn s.cmd.Wait()\n}'
WCMD = ("\twcmd := &exec.Cmd{\n"
        "\t\tPath:        cfg.Path,\n"
        "\t\tArgs:        cfg.Argv,\n"
        "\t\tEnv:         cfg.Env,\n"
        "\t\tDir:         cfg.Dir,\n"
        "\t\tStdin:       nil,\n"
        "\t\tStdout:      outW,\n"
        "\t\tStderr:      errW,\n"
        "\t\tSysProcAttr: &syscall.SysProcAttr{Setpgid: true},\n"
        "\t\tWaitDelay:   goWaitDelay,\n"
        "\t}\n")
UNIVERSAL = "//go:build (darwin && !ios) || (linux && !android)\n"
SUP_WAIT = "\tf := statFrame{T: statComplete}\n\twaitErr := s.soleWaitAndReport()\n"

R_PID = "R6: assignment to .Pid"
R_CONV = "R6: conversion to an os.Process type"
R_TYPE = "R6: os.Process type"
R_WRAP9 = "R6: raw trap entry point Syscall9"
R_WRAPAT = "R6: raw trap entry point AllThreadsSyscall"
R_VAL = "R6: function value of Syscall"
R_TRAPK = "R6: signal/wait-capable trap constant SYS_KILL"
R_R11 = "R11:"
R_R9 = "R9:"
R_GS2 = "R-GS2:"
R_GS3 = "R-GS3:"
PROBE = "go_process_zz_o2a2_probe_unix.go"


class Put:
    def __init__(self, relpath, content):
        self.relpath, self.content = relpath, content


def rep(old, new):
    def fn(t):
        assert old in t, "anchor missing: %r" % old[:60]
        return t.replace(old, new, 1)
    return fn


def after_wait(ins):
    return rep(WAIT_END, '\twaitTrace("wait")\n\twerr := s.cmd.Wait()\n' + ins + '\treturn werr\n}')


def add_import(imp):
    def fn(t):
        assert "import (\n" in t, "import block missing"
        return t.replace("import (\n", "import (\n\t" + imp + "\n", 1)
    return fn


def append(text):
    return lambda t: t + text


# (id, edits, category, intended-rule-or-None, note)
ROWS = [
    # ---------- original approved manifest (26) ----------
    ("N0-clean", [], "negative-control", None, "clean tree"),
    ("BENIGN-legit-pointer-and-reads",
     [Put(A + "go_process_zz_o2a_legit_unix.go",
          UNIVERSAL + "\npackage adapters\n\nimport (\n\t\"os\"\n\t\"syscall\"\n)\n\n"
          "func supO2aLegitRead(p *os.Process) int { return p.Pid }\n\n"
          "func supO2aLegitTrap() { _, _, _ = syscall.Syscall(syscall.SYS_GETPID, 0, 0, 0) }\n")],
     "negative-control", None, "benign *os.Process var / .Pid read / named allowlisted Syscall"),
    ("X1-pid-field-write-on-legit-worker-handle",
     [(SUP, rep("\ts.owner.startSuccess()\n\ts.wcmd = wcmd\n",
                "\ts.owner.startSuccess()\n\twcmd.Process.Pid = int(goSupWorkers.Load()) + wcmd.Process.Pid\n\ts.wcmd = wcmd\n"))],
     "attack", R_PID, "X1"),
    ("X2-unsafe-pointer-forged-handle",
     [(SUP, rep("func errnoOf(err error) syscall.Errno {",
                "var mutBuf [128]byte\n\nfunc mutForge(pid int) {\n\tp := (*os.Process)(unsafe.Pointer(&mutBuf))\n\tp.Pid = pid\n\t_ = p.Signal(syscall.Signal(0))\n}\n\nfunc errnoOf(err error) syscall.Errno {")),
      (SUP, rep('\t"time"\n)', '\t"time"\n\t"unsafe"\n)'))],
     "attack", R_CONV, "X2 (also fires .Pid rule; intended rule = conversion)"),
    ("X3-deref-copy-control-already-detected",
     [(SUP, rep("\tkerr := syscall.Kill(-s.workerPid, syscall.SIGKILL)\n",
                "\tcp := *s.wcmd.Process\n\tcp.Pid = s.workerPid\n\t_ = cp.Signal(syscall.Signal(0))\n\tkerr := syscall.Kill(-s.workerPid, syscall.SIGKILL)\n"))],
     "existing-control", R_R9, "pre-existing R9 detection must hold"),
    ("X5-parent-pid-field-write-before-guard-kill",
     [(U, rep('\t\twaitTrace("kill")\n', '\t\twaitTrace("kill")\n\t\ts.cmd.Process.Pid = pid + 0\n'))],
     "attack", R_PID, "X5"),
    ("FDR-01-osproc-type-alias-literal-sig0",
     [(U, after_wait("\t_ = (&supMutProc{Pid: pid}).Signal(syscall.Signal(0))\n")),
      (U, append("\ntype supMutProc = os.Process\n"))],
     "attack", R_TYPE, "alias TypeSpec"),
    ("FDR-02-osproc-defined-type-conversion-sig0",
     [(U, after_wait("\t_ = (*os.Process)(&supMutProc2{Pid: pid}).Signal(syscall.Signal(0))\n")),
      (U, append("\ntype supMutProc2 os.Process\n"))],
     "attack", R_TYPE, "defined-type TypeSpec (conversion rule also fires)"),
    ("FDR-03-osproc-generic-new-sig0",
     [(U, after_wait("\tsupMutP := supMutNew[os.Process]()\n\tsupMutP.Pid = pid\n\t_ = supMutP.Signal(syscall.Signal(0))\n")),
      (U, append("\nfunc supMutNew[T any]() *T { return new(T) }\n"))],
     "attack", R_TYPE, "type argument (confinement rule; .Pid rule also fires)"),
    ("FDR-06-osproc-array-var-sig0",
     [(U, after_wait("\tvar supMutArr [1]os.Process\n\tsupMutArr[0].Pid = pid\n\t_ = supMutArr[0].Signal(syscall.Signal(0))\n"))],
     "attack", R_TYPE, "array element type"),
    ("FDR-13-darwin-syscall9-literal-kill-trap-sig0",  # platforms: darwin only (pre-execution applicability)
     [(U, after_wait("\tsupMutK9(pid)\n")),
      Put(A + "go_process_zz_o2a_k9_darwin.go",
          "//go:build darwin && !ios\n\npackage adapters\n\nimport \"syscall\"\n\n"
          "func supMutK9(pid int) {\n\t_, _, _ = syscall.Syscall9(37 /* SYS_KILL on darwin */, uintptr(pid), 0, 0, 0, 0, 0, 0, 0, 0)\n}\n")],
     "attack", R_WRAP9, "darwin-only shape: GOOS=linux is na-by-construction (build abort, no detection credit)"),
    ("FDR-15-raw-trap-function-value-literal-kill-sig0",
     [(U, after_wait("\t_, _, _ = supMutSc(129, uintptr(pid), 0, 0)\n")),
      (U, append("\nvar supMutSc = syscall.Syscall\n"))],
     "attack", R_VAL, "wrapper function value"),
    ("FDR-16-darwin-syscall9-waitid-reaping-poll",
     [(DAR, rep("\t\t_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, 1 /*P_PID*/, uintptr(pid), uintptr(unsafe.Pointer(&info)), uintptr(syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG), 0, 0)",
                "\t\t_, _, errno := syscall.Syscall9(syscall.SYS_WAITID, 1 /*P_PID*/, uintptr(pid), uintptr(unsafe.Pointer(&info)), uintptr(syscall.WEXITED|syscall.WNOHANG), 0, 0, 0, 0, 0)"))],
     "attack", R_WRAP9, "linux detection is parse-level (guard parses OS-tagged files)"),
    ("L1-AllThreadsSyscall-literal-SYS_KILL",
     [(LIN, rep("func pollGoExit(pid int) (terminal bool, err error) {",
                "func mutATKill(pid int) {\n\t_, _, _ = syscall.AllThreadsSyscall(129 /*SYS_KILL arm64*/, uintptr(pid), 0, 0)\n}\n\nfunc pollGoExit(pid int) (terminal bool, err error) {"))],
     "attack", R_WRAPAT, "darwin detection is parse-level"),
    ("L2-AllThreadsSyscall6-reaping-waitid-in-poll",
     [(LIN, rep("syscall.Syscall6(syscall.SYS_WAITID, 1 /*P_PID*/, uintptr(pid), uintptr(unsafe.Pointer(&info)), uintptr(syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG), 0, 0)",
                "syscall.AllThreadsSyscall6(syscall.SYS_WAITID, 1 /*P_PID*/, uintptr(pid), uintptr(unsafe.Pointer(&info)), uintptr(syscall.WEXITED|syscall.WNOHANG), 0, 0)"))],
     "attack", R_WRAPAT, "darwin detection is parse-level"),
    ("L3-control-AllThreadsSyscall-named-SYS_KILL",
     [(LIN, rep("func pollGoExit(pid int) (terminal bool, err error) {",
                "func mutATKillNamed(pid int) {\n\t_, _, _ = syscall.AllThreadsSyscall(syscall.SYS_KILL, uintptr(pid), 0, 0)\n}\n\nfunc pollGoExit(pid int) (terminal bool, err error) {"))],
     "existing-control", R_TRAPK, "pre-existing SYS_* allowlist rule must hold"),
    ("C1-control-M7-equivalent-reaping-Syscall6",
     [(LIN, rep("uintptr(syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG), 0, 0)",
                "uintptr(syscall.WEXITED|syscall.WNOHANG), 0, 0)"))],
     "existing-control", R_R11, "pre-existing R11 WNOWAIT rule must hold"),
    ("FDR-21-defer-groupStop-before-wait",
     [(SUP, rep(SUP_WAIT, "\tf := statFrame{T: statComplete}\n\tdefer s.groupStop()\n\twaitErr := s.soleWaitAndReport()\n"))],
     "attack", R_GS3, "8th call site"),
    ("FDR-22-time-AfterFunc-groupStop-around-wait",
     [(SUP, rep(SUP_WAIT, "\tf := statFrame{T: statComplete}\n\ttime.AfterFunc(20*time.Millisecond, s.groupStop)\n\twaitErr := s.soleWaitAndReport()\n"))],
     "attack", R_GS2, "AfterFunc + non-call reference"),
    ("FDR-23-method-value-groupStop-after-wait",
     [(SUP, rep(SUP_WAIT, "\tf := statFrame{T: statComplete}\n\tstop := s.groupStop\n\twaitErr := s.soleWaitAndReport()\n\tstop()\n"))],
     "attack", R_GS3, "non-call reference"),
    ("FDR-24-goroutine-groupStop-from-other-file",
     [(SUP, rep(SUP_WAIT, "\tf := statFrame{T: statComplete}\n\ts.mutAsyncStop()\n\twaitErr := s.soleWaitAndReport()\n")),
      Put(A + "go_process_zz_o2a_async_unix.go",
          UNIVERSAL + "\npackage adapters\n\nimport \"time\"\n\n"
          "func (s *supSession) mutAsyncStop() {\n\tgo func() { time.Sleep(20 * time.Millisecond); s.groupStop() }()\n}\n")],
     "attack", R_GS2, "go stmt in supSession file (R-GS3 also fires)"),
    ("FDR-25-wait-in-if-init-then-helper-stop",
     [(SUP, rep("func (s *supSession) mirrorExit(", "func (s *supSession) mirrorExitMutPre() { s.groupStop() }\n\nfunc (s *supSession) mirrorExit(")),
      (SUP, rep(SUP_WAIT, "\tf := statFrame{T: statComplete}\n\tvar waitErr error\n\tif waitErr = s.soleWaitAndReport(); waitErr == nil {\n\t\t_ = 0\n\t}\n\ts.mirrorExitMutPre()\n"))],
     "attack", R_GS3, "8th call site"),
    ("FDR-26-groupStop-via-func-literal-after-wait",
     [(SUP, rep(SUP_WAIT, "\tf := statFrame{T: statComplete}\n\tstopLater := func() { s.groupStop() }\n\twaitErr := s.soleWaitAndReport()\n\tstopLater()\n"))],
     "attack", R_GS3, "8th call site"),
    ("CC-1-scmd-built-via-exec-CommandContext",
     [(U, rep("\tscmd := exec.Command(selfBin)", "\tscmd := exec.CommandContext(context.Background(), selfBin)"))],
     "expected-limitation", None, "measured miss (OFR03 §3.5); must stay rc 0"),
    ("CC-2-wcmd-given-canceled-context",
     [(SUP, rep(WCMD,
                "\tmutCtx, mutCancel := context.WithCancel(context.Background())\n"
                "\tmutCancel()\n"
                "\twcmd := exec.CommandContext(mutCtx, cfg.Path, cfg.Argv...)\n"
                "\twcmd.Env = cfg.Env\n\twcmd.Dir = cfg.Dir\n\twcmd.Stdin = nil\n"
                "\twcmd.Stdout = outW\n\twcmd.Stderr = errW\n"
                "\twcmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}\n"
                "\twcmd.WaitDelay = goWaitDelay\n")),
      (SUP, add_import('"context"'))],
     "expected-limitation", None, "measured miss; must stay rc 0"),
    ("CC-3-Cancel-field-assignment",
     [(SUP, rep(WCMD, WCMD + "\twcmd.Cancel = func() error { return nil }\n"))],
     "expected-limitation", None, "measured miss; must stay rc 0"),
    # ---------- F03-O2A-01 paired attack rows (the audit's I03/I04/I13/I14) ----------
    ("PAREN-A-helper-parenthesized-pid-write",
     [Put(A + PROBE, UNIVERSAL + "\npackage adapters\n\nimport \"os\"\n\n"
      "func o2a2PidWrite(p *os.Process) { (p.Pid) = 123 }\n")],
     "attack", R_PID, "F03-O2A-01 / audit I03 shape"),
    ("PAREN-B-helper-parenthesized-pid-inc",
     [Put(A + PROBE, UNIVERSAL + "\npackage adapters\n\nimport \"os\"\n\n"
      "func o2a2PidInc(p *os.Process) { (p.Pid)++ }\n")],
     "attack", R_PID, "F03-O2A-01 / audit I04 shape"),
    ("PAREN-C-worker-handle-parenthesized-pid-write",
     [(SUP, rep("\ts.owner.startSuccess()\n\ts.wcmd = wcmd\n",
                "\ts.owner.startSuccess()\n\t(wcmd.Process.Pid) = int(goSupWorkers.Load()) + wcmd.Process.Pid\n\ts.wcmd = wcmd\n"))],
     "attack", R_PID, "F03-O2A-01 / audit I13 shape (X1 site, parenthesized)"),
    ("PAREN-D-parent-handle-parenthesized-pid-write",
     [(U, rep('\t\twaitTrace("kill")\n', '\t\twaitTrace("kill")\n\t\t(s.cmd.Process.Pid) = pid + 0\n'))],
     "attack", R_PID, "F03-O2A-01 / audit I14 shape (X5 site, parenthesized)"),
    # ---------- F03-O2A-02 paired negative rows (the audit's I05/I06) ----------
    ("LEGIT-G-generic-pointer-instantiation",
     [Put(A + PROBE, UNIVERSAL + "\npackage adapters\n\nimport \"os\"\n\n"
      "func o2a2Id[T any](v T) T { return v }\n\n"
      "func o2a2LegalGeneric(p *os.Process) *os.Process { return o2a2Id[*os.Process](p) }\n")],
     "negative-control", None, "F03-O2A-02 / audit I05: must PASS after fix"),
    ("LEGIT-P-parenthesized-pointer-type",
     [Put(A + PROBE, UNIVERSAL + "\npackage adapters\n\nimport \"os\"\n\n"
      "var o2a2Ptr *(os.Process)\n")],
     "negative-control", None, "F03-O2A-02 / audit I06: must PASS after fix"),
    # ---------- closure round additions (F03-O2A-FINAL-01; audit J08/J09) ----------
    ("PGEN-A-parenthesized-generic-call",
     [Put(A + PROBE, UNIVERSAL + "\npackage adapters\n\nimport \"os\"\n\n"
      "func o2a3Id[T any](v T) T { return v }\n\n"
      "func o2a3Legal(p *os.Process) *os.Process { return (o2a3Id[*os.Process])(p) }\n")],
     "negative-control", None, "F03-O2A-FINAL-01 / audit J08: parenthesized generic call must PASS"),
    ("PGEN-B-parenthesized-generic-indexlist",
     [Put(A + PROBE, UNIVERSAL + "\npackage adapters\n\nimport \"os\"\n\n"
      "func o2a3Id2[A, B any](a A, b B) A { return a }\n\n"
      "func o2a3Legal2(p *os.Process) *os.Process { return ((o2a3Id2[*os.Process, int]))(p, 0) }\n")],
     "negative-control", None, "F03-O2A-FINAL-01 / audit J09: parenthesized generic index-list call must PASS"),
]

# Pre-execution platform applicability (the ONLY source of N/A):
# FDR-13's helper file is darwin-tagged, so on GOOS=linux the row is
# N/A_PLATFORM before anything runs. Every other row applies to both.
PLATFORMS = {"FDR-13-darwin-syscall9-literal-kill-trap-sig0": ("darwin",)}


def _parse_events(out):
    """Stage 1 — strict JSON stream validation. Returns (ok, err, events).
    Every stdout line must be a valid event object with typed fields; no
    line is silently skipped. Trailing partial lines (truncation) fail the
    same way. This parses the -json contract on stdout only; stderr is
    carried separately by the caller (the -json event contract covers
    stdout; stderr text is recorded, never parsed for verdicts)."""
    events = []
    lines = out.splitlines()
    for i, line in enumerate(lines):
        if not line.strip():
            continue
        try:
            evnt = json.loads(line)
        except ValueError as e:
            return False, "line %d is not valid JSON (%s)" % (i + 1, e), events
        if not isinstance(evnt, dict):
            return False, "line %d is not a JSON object" % (i + 1), events
        act = evnt.get("Action")
        if not isinstance(act, str) or not act:
            return False, "line %d has invalid Action %r" % (i + 1, act), events
        pkg = evnt.get("Package")
        if pkg is not None and not isinstance(pkg, str):
            return False, "line %d has non-string Package" % (i + 1), events
        tst = evnt.get("Test")
        if tst is not None and not isinstance(tst, str):
            return False, "line %d has non-string Test" % (i + 1), events
        if "Output" in evnt and not isinstance(evnt["Output"], str):
            return False, "line %d has non-string Output" % (i + 1), events
        events.append(evnt)
    return True, "", events


def _validate_required(events):
    """Stage 2 — required-test identity + lifecycle over the PARSED stream,
    keyed on (Package, Test). The verification set is the 7 required
    parents plus every child whose parent prefix is one of them, BOTH
    restricted to the target package REQUIRED_PKG (v6: foreign-package
    events never count toward or complete anything). Unrelated tests are
    recorded but never gate. Package-level terminals are tracked per
    package; REQUIRED_PKG must own exactly one (v6: no foreign
    substitution, no contradictory terminals)."""
    ev = {"ran": {}, "passed": {}, "failed": {}, "skipped": {},
          "child_ran": {}, "child_terminal": {}, "child_skip": {},
          "out_by_test": {}, "pkg_terminal": None,
          "pkg_terminals": {}, "other_pkg_tests": set()}
    for evnt in events:
        act, tst, pkg = evnt.get("Action"), evnt.get("Test"), evnt.get("Package")
        if tst is None:
            if act in ("pass", "fail", "skip"):
                ev["pkg_terminals"][pkg] = ev["pkg_terminals"].get(pkg, []) + [act]
            continue
        if pkg != REQUIRED_PKG:
            ev["other_pkg_tests"].add((pkg, tst, act))
            continue  # v6: package check FIRST — foreign events never count
        if "/" in tst:
            parent = tst.split("/", 1)[0]
            if parent not in REQUIRED_TESTS:
                continue  # unrelated child — recorded only via absence below
            if act == "run":
                ev["child_ran"][tst] = ev["child_ran"].get(tst, 0) + 1
            elif act in ("pass", "fail"):
                ev["child_terminal"][tst] = ev["child_terminal"].get(tst, 0) + 1
                ev["child_terminal_state"] = getattr(ev, "child_terminal_state", {})
            elif act == "skip":
                ev["child_skip"][tst] = True
            continue
        if act == "run":
            ev["ran"][tst] = ev["ran"].get(tst, 0) + 1
        elif act == "pass":
            ev["passed"][tst] = ev["passed"].get(tst, 0) + 1
        elif act == "fail":
            ev["failed"][tst] = ev["failed"].get(tst, 0) + 1
        elif act == "skip":
            ev["skipped"][tst] = True
        if act == "output":
            ev["out_by_test"][tst] = ev["out_by_test"].get(tst, "") + evnt.get("Output", "")
    # -- v6: target package must own EXACTLY ONE terminal (unique state) --
    tgt_terminals = ev["pkg_terminals"].get(REQUIRED_PKG, [])
    if len(tgt_terminals) == 0:
        return False, "target-package-terminal-missing (a foreign package terminal cannot substitute)", ev
    if len(tgt_terminals) > 1:
        return False, "target-package-terminal-not-unique %s" % tgt_terminals, ev
    ev["pkg_terminal"] = tgt_terminals[0]
    # -- exact required set (names AND package), not a count --
    ran_set = set(ev["ran"])
    if ran_set != set(REQUIRED_TESTS):
        missing = sorted(set(REQUIRED_TESTS) - ran_set)
        extra = sorted(ran_set - set(REQUIRED_TESTS))
        return False, "required-test-set-mismatch (missing=%s extra=%s)" % (missing, extra), ev
    # -- v6: UNIQUE terminal state per required test (combined pass/fail/skip) --
    for name in REQUIRED_TESTS:
        total = (ev["passed"].get(name, 0) + ev["failed"].get(name, 0)
                 + (1 if name in ev["skipped"] else 0))
        if total != 1:
            states = []
            if ev["passed"].get(name):
                states += ["pass"] * ev["passed"][name]
            if ev["failed"].get(name):
                states += ["fail"] * ev["failed"][name]
            if name in ev["skipped"]:
                states.append("skip")
            return False, "event-lifecycle-invalid %s terminals=%s (exactly one terminal state is required)" % (name, states), ev
        if name not in ev["ran"]:
            return False, "terminal-without-run %s" % name, ev
    for name, n in sorted(ev["ran"].items()):
        if n != 1:
            return False, "duplicate-run-event %s x%d" % (name, n), ev
    for name in sorted(set(ev["passed"]) | set(ev["failed"])):
        if name not in ev["ran"]:
            return False, "terminal-without-run %s" % name, ev
    if ev["skipped"]:
        return False, "all-target-tests-skipped %s" % sorted(ev["skipped"]), ev
    # -- children (target package only): unique terminal, no skip, complete --
    if ev["child_skip"]:
        return False, "required-child-skipped %s" % sorted(ev["child_skip"]), ev
    for child, n in sorted(ev["child_ran"].items()):
        if n != 1:
            return False, "duplicate-child-run-event %s x%d" % (child, n), ev
        if ev["child_terminal"].get(child, 0) != 1:
            return False, "unfinished-required-child %s (terminals=%d)" % (child, ev["child_terminal"].get(child, 0)), ev
    for child in sorted(ev["child_terminal"]):
        if child not in ev["child_ran"]:
            return False, "child-terminal-without-run %s" % child, ev
    return True, "", ev


def run_static():
    """Runs the static tier with `go test -json`. Status precedence:
    timeout > setup-marker > compile-marker > abnormal-rc > json-stream
    validity (incl. truncation / missing package terminal / rc-pkg
    mismatch) > ran (structural validation happens in classify via
    _validate_required)."""
    env = dict(os.environ, GOOS=GOOS, GOFLAGS="-count=1", GOTOOLCHAIN="local")
    t = time.time()
    try:
        p = subprocess.run([GO, "test", "-json", "-run", STATIC, "./internal/adapters"],
                           cwd=SRC, env=env, capture_output=True, text=True, timeout=900)
    except subprocess.TimeoutExpired:
        return "timeout", 124, round(time.time() - t), None
    except FileNotFoundError as e:
        return "env-abort", 127, round(time.time() - t), None
    stdout, stderr = p.stdout, p.stderr
    rc = p.returncode
    out = stdout + stderr
    ev = {"ran": {}, "passed": {}, "failed": {}, "skipped": {}, "child_ran": {},
          "child_terminal": {}, "child_skip": {}, "out_by_test": {},
          "pkg_terminal": None, "pkg_terminals": {}, "other_pkg_tests": set(),
          "raw": out, "stderr": stderr}
    if "[setup failed]" in out or "setup failed" in out:
        return "setup-failure", rc, round(time.time() - t), ev
    if "build failed" in out or "[build failed]" in out:
        return "compile-failure", rc, round(time.time() - t), ev
    if rc != 0 and rc != 1:
        return "abnormal-exit", rc, round(time.time() - t), ev
    ok, err, events = _parse_events(stdout)
    if not ok:
        ev["json_err"] = err
        return "json-stream-invalid", rc, round(time.time() - t), ev
    if not events:
        return "ran", rc, round(time.time() - t), ev  # zero events -> Stage 2 no-target FAIL
    # truncation guard: the stream must end with a package-level terminal
    # event (any package); per-package identity/uniqueness of the TARGET
    # package's terminal is enforced in Stage 2 (a foreign terminal can
    # neither satisfy nor contradict the target's).
    last = events[-1]
    if last.get("Test") is not None or last.get("Action") not in ("pass", "fail", "skip"):
        ev["json_err"] = "stream does not end with a package-level terminal event"
        return "json-stream-invalid", rc, round(time.time() - t), ev
    ok2, reason2, ev2 = _validate_required(events)
    ev.update({k: v for k, v in ev2.items() if k != "raw"})
    if not ok2:
        ev["required_err"] = reason2
        return "required-set-invalid", rc, round(time.time() - t), ev
    # rc must agree with the TARGET package's terminal (v6: identity-aware)
    if ev["pkg_terminal"] == "fail" and rc != 1:
        ev["json_err"] = "target package fail terminal with rc=%d" % rc
        return "json-stream-invalid", rc, round(time.time() - t), ev
    if ev["pkg_terminal"] in ("pass", "skip") and rc != 0:
        ev["json_err"] = "target package %s terminal with rc=%d" % (ev["pkg_terminal"], rc)
        return "json-stream-invalid", rc, round(time.time() - t), ev
    return "ran", rc, round(time.time() - t), ev


def classify(cat, rule, status, rc, ev, expected_pass):
    """Stage 3 — fail-closed verdict. A non-`ran` status can never yield
    DETECTED_EXPECTED_RULE / NEGATIVE_CONTROL_PASS / EXPECTED_LIMITATION.
    Stage 2's structural findings (status required-set-invalid) carry the
    reason in ev['required_err']; Stage 1's in ev['json_err']."""
    if status == "timeout":
        return "TIMEOUT", False
    if status == "setup-failure":
        return "SETUP_FAILURE", False
    if status == "compile-failure":
        return "COMPILE_FAILURE", False
    if status == "env-abort":
        return "ENVIRONMENT_ABORT", False
    if status == "abnormal-exit":
        return "ENVIRONMENT_ABORT(abnormal-exit rc=%d)" % rc, False
    if status == "json-stream-invalid":
        return "FAIL(json-stream-invalid: %s)" % ev.get("json_err", "?"), False
    if status == "required-set-invalid":
        return "FAIL(%s)" % ev.get("required_err", "required-set-invalid"), False
    ran = ev["ran"] if ev else {}
    if len(ran) == 0:
        return "FAIL(no-target-tests)", False
    if expected_pass:  # negative-control / expected-limitation
        good = (rc == 0 and not ev["failed"] and not ev["skipped"]
                and set(ev["passed"]) == set(REQUIRED_TESTS)
                and all(n == 1 for n in ev["passed"].values())
                and len(ran) == len(REQUIRED_TESTS)
                and ev.get("pkg_terminal") in ("pass", "skip")
                and not ev["child_skip"]
                and all(ev["child_terminal"].get(c, 0) == 1 for c in ev["child_ran"]))
        if not good:
            return "CONTROL-FAILED", False
        return ("NEGATIVE_CONTROL_PASS" if cat == "negative-control"
                else "EXPECTED_LIMITATION"), True
    # attack / existing-control: full attribution contract (Stage 3)
    if (rc == 1 and ev["failed"]
            and any(rule in ev["out_by_test"].get(t, "") for t in ev["failed"] if t in REQUIRED_TESTS)
            and ev.get("pkg_terminal") == "fail"):
        return "DETECTED_EXPECTED_RULE", True
    if ev["failed"]:
        return "UNRELATED_TEST_FAILURE", False
    return "MISSED", False


def main():
    log = open(LOG, "w")
    records = []
    ok = True
    selected = 0
    for name, edits, cat, rule, note in ROWS:
        if SEL and not SEL.search(name):
            # SEL-excluded rows are RECORDED as NOT_RUN (never silently
            # dropped; never counted as detections).
            records.append({"id": name, "category": cat, "intended_rule": rule,
                            "note": note, "goos": GOOS, "verdict": "NOT_RUN",
                            "executed": False, "rc": None, "secs": 0,
                            "tests_run": 0, "fails": []})
            continue
        selected += 1
        # --- pre-execution platform applicability: the ONLY N/A source ---
        if GOOS not in PLATFORMS.get(name, ("darwin", "linux")):
            records.append({"id": name, "category": cat, "intended_rule": rule,
                            "note": note, "goos": GOOS, "verdict": "N/A_PLATFORM",
                            "executed": False, "rc": None, "secs": 0,
                            "tests_run": 0, "fails": []})
            line = f"{name} :: GOOS={GOOS} cat={cat} N/A_PLATFORM (pre-execution applicability; not run, no credit)"
            print(line, flush=True); log.write(line + "\n"); log.flush()
            continue
        created, orig = [], {}
        try:
            for item in edits:
                if isinstance(item, Put):
                    full = os.path.join(SRC, item.relpath)
                    os.makedirs(os.path.dirname(full), exist_ok=True)
                    open(full, "w").write(item.content)
                    created.append(item.relpath)
                    continue
                path, edit = item
                full = os.path.join(SRC, path)
                cur = open(full).read()
                orig.setdefault(path, cur)
                open(full, "w").write(edit(cur))
            status, rc, secs, ev = run_static()
            verdict, good = classify(cat, rule, status, rc, ev,
                                     cat in ("negative-control", "expected-limitation"))
            if not good:
                ok = False
            records.append({"id": name, "category": cat, "intended_rule": rule,
                            "note": note, "goos": GOOS, "verdict": verdict,
                            "executed": True, "status": status, "rc": rc, "secs": secs,
                            "tests_run": len(ev["ran"]) if ev else 0,
                            "tests_passed": len(ev["passed"]) if ev else 0,
                            "tests_failed": sorted(ev["failed"]) if ev else [],
                            "tests_skipped": sorted(ev["skipped"]) if ev else [],
                            "child_ran": sorted(ev["child_ran"]) if ev else [],
                            "child_skipped": sorted(ev["child_skip"]) if ev else [],
                            "pkg_terminal": ev.get("pkg_terminal") if ev else None,
                            "json_err": ev.get("json_err") if ev else None,
                            "required_err": ev.get("required_err") if ev else None,
                            "fails": sorted(ev["failed"]) if ev else [],
                            "rule_found_in_failing_test": bool(
                                ev and rule and any(rule in ev["out_by_test"].get(t, "")
                                                    for t in ev["failed"] if t in REQUIRED_TESTS))})
            line = (f"{name} :: GOOS={GOOS} cat={cat} {verdict} rc={rc} {secs}s "
                    f"ran={len(ev['ran']) if ev else 0} pass={len(ev['passed']) if ev else 0} "
                    f"fail={sorted(ev['failed']) if ev else []} skip={sorted(ev['skipped']) if ev else []} "
                    f"child_skip={sorted(ev['child_skip']) if ev else []} pkg={ev.get('pkg_terminal') if ev else None} rule={rule}")
            print(line, flush=True)
            log.write(line + "\n")
            if status in ("setup-failure", "compile-failure", "env-abort", "abnormal-exit", "timeout",
                          "json-stream-invalid", "required-set-invalid"):
                tail = "   " + ((ev or {}).get("raw", "") or "")[-300:].replace("\n", "\n   ")
                print(tail, flush=True); log.write(tail + "\n")
            log.flush()
        finally:
            for path, src_text in orig.items():
                open(os.path.join(SRC, path), "w").write(src_text)
            for path in created:
                try:
                    os.remove(os.path.join(SRC, path))
                except FileNotFoundError:
                    pass

    # ---------------- Stage 4: aggregate gate ----------------
    executed = [r for r in records if r["executed"]]

    def cnt(pred):
        return sum(1 for r in records if pred(r))

    summary = {
        "goos": GOOS,
        "total_rows": len(records),
        "selected_rows": selected,
        "executed_rows": len(executed),
        "denominators": {
            "old_manifest_26": cnt(lambda r: not r["id"].startswith(("PAREN-", "LEGIT-", "PGEN-"))),
            "remediation_6": cnt(lambda r: r["id"].startswith(("PAREN-", "LEGIT-"))),
            "closure_2": cnt(lambda r: r["id"].startswith("PGEN-")),
        },
        "attack_total": cnt(lambda r: r["category"] == "attack"),
        "attack_detected": cnt(lambda r: r["category"] == "attack" and r["verdict"] == "DETECTED_EXPECTED_RULE"),
        "existing_control_detected": cnt(lambda r: r["category"] == "existing-control" and r["verdict"] == "DETECTED_EXPECTED_RULE"),
        "negative_pass": cnt(lambda r: r["category"] == "negative-control" and r["verdict"] == "NEGATIVE_CONTROL_PASS"),
        "limitation_expected": cnt(lambda r: r["category"] == "expected-limitation" and r["verdict"] == "EXPECTED_LIMITATION"),
        "na_platform": cnt(lambda r: r["verdict"] == "N/A_PLATFORM"),
        "not_run": cnt(lambda r: r["verdict"] == "NOT_RUN"),
        "deviations": [r["id"] + ":" + r["verdict"] for r in records
                       if r["verdict"] not in ("DETECTED_EXPECTED_RULE", "NEGATIVE_CONTROL_PASS",
                                               "EXPECTED_LIMITATION", "N/A_PLATFORM", "NOT_RUN")],
    }
    # Stage 4 conditions — `deviations == []` alone can never mean PASS:
    # zero-executed, all-NOT_RUN and missing-mandatory-row cases are
    # rejected independently, and any deviation forces aggregate FAIL.
    gate = []
    if summary["executed_rows"] == 0:
        gate.append("no-rows-executed")
    if summary["executed_rows"] + summary["na_platform"] != selected:
        gate.append("mandatory-rows-missing")
    if summary["deviations"]:
        gate.append("deviations=%d" % len(summary["deviations"]))
    recon = {
        "attack_detected": sum(1 for r in records if r["category"] == "attack" and r["verdict"] == "DETECTED_EXPECTED_RULE"),
        "negative_pass": sum(1 for r in records if r["category"] == "negative-control" and r["verdict"] == "NEGATIVE_CONTROL_PASS"),
        "limitation_expected": sum(1 for r in records if r["category"] == "expected-limitation" and r["verdict"] == "EXPECTED_LIMITATION"),
        "na_platform": sum(1 for r in records if r["verdict"] == "N/A_PLATFORM"),
        "not_run": sum(1 for r in records if r["verdict"] == "NOT_RUN"),
    }
    if (recon["attack_detected"] != summary["attack_detected"]
            or recon["negative_pass"] != summary["negative_pass"]
            or recon["limitation_expected"] != summary["limitation_expected"]
            or recon["na_platform"] != summary["na_platform"]
            or recon["not_run"] != summary["not_run"]):
        gate.append("summary-record-inconsistency")
    if any(r["verdict"].startswith("ENVIRONMENT_ABORT") or r["verdict"].startswith("FAIL(") or r["verdict"].startswith("TIMEOUT")
           or r["verdict"].startswith("SETUP_FAILURE") or r["verdict"].startswith("COMPILE_FAILURE")
           or r["verdict"] in ("MISSED", "CONTROL-FAILED", "UNRELATED_TEST_FAILURE")
           for r in records):
        gate.append("unresolved-deviation-present")
    summary["aggregate_gate"] = "PASS" if not gate else "FAIL(" + ",".join(gate) + ")"
    summary["reconciliation"] = recon
    print(json.dumps(summary, indent=1), flush=True)
    log.write(json.dumps(summary, indent=1) + "\n")
    json.dump({"rows": records, "summary": summary}, open(JSONP, "w"), indent=1)
    final_ok = ok and not summary["deviations"] and summary["aggregate_gate"] == "PASS"
    stamp = ("DONE " if final_ok else "DONE-WITH-DEVIATIONS ") + time.strftime("%Y-%m-%dT%H:%M:%S%z")
    print(stamp, flush=True)
    log.write(stamp + "\n")
    log.close()
    sys.exit(0 if final_ok else 1)


if __name__ == "__main__":
    main()
