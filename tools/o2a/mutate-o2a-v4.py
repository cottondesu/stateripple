#!/usr/bin/env python3
"""Option 2a final-two remediation mutation harness (v4) — STATIC TIER ONLY.

v4 (F03-O2A-CLOSURE-01): STRUCTURED, FAIL-CLOSED RESULT VERIFICATION.
Differences vs v3:
  * `go test -json` events are parsed: per-test run/pass/fail/skip states
    and per-test output text. Detection attribution requires the expected
    rule inside the OUTPUT OF A TEST THAT FAILED — not a global stdout
    substring. Parent-level success alone, exit code 0 alone, or stdout
    string matching alone never establish a verdict.
  * All-target-tests-SKIPPED runs are FAIL (never NEGATIVE_CONTROL_PASS /
    EXPECTED_LIMITATION); zero target tests run is FAIL; an incomplete run
    (ran != terminal count) is FAIL.
  * Abnormal subprocess exit codes (rc not in {0,1}: crash/signal/124/2…)
    with otherwise-perfect output are ENVIRONMENT_ABORT deviations — never
    DETECTED (the audit's rc124/-9/2 counterexamples).
  * SEL-unselected rows produce explicit NOT_RUN records; an empty
    execution set (zero rows executed) makes the whole harness exit
    non-zero (no rows[]-DONE-rc0 success).
  * Aggregate gate: the summary is recomputed from the per-row records and
    cross-checked; SKIP / N/A_PLATFORM / NOT_RUN / abnormal rows are never
    counted as detections; any deviation blocks exit 0.
  * Manifest unchanged: old 26 + remediation 6 + closure 2 = 34 rows;
    per-OS applicability unchanged (FDR-13 darwin-only, pre-execution).
  * Safety unchanged: static tier only; full/runtime tier NOT RUN.

Usage: mutate-o2a-v4.py <staged-src> <log> <json> [name-regex]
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


def run_static():
    """Runs the static tier with `go test -json` and parses the event
    stream. Returns (status, rc, secs, ev) where ev is a dict of
    per-test structured results:
      ran / passed / failed / skipped (top-level test name sets),
      out_by_test (output text per test), pkg_fail (bool).
    status: ran | timeout | setup-failure | compile-failure |
            abnormal-exit | env-abort."""
    env = dict(os.environ, GOOS=GOOS, GOFLAGS="-count=1", GOTOOLCHAIN="local")
    t = time.time()
    try:
        p = subprocess.run([GO, "test", "-json", "-run", STATIC, "./internal/adapters"],
                           cwd=SRC, env=env, capture_output=True, text=True, timeout=900)
    except subprocess.TimeoutExpired:
        return "timeout", 124, round(time.time() - t), None
    except FileNotFoundError as e:
        return "env-abort", 127, round(time.time() - t), None
    out = p.stdout + p.stderr
    rc = p.returncode
    ev = {"ran": set(), "passed": set(), "failed": set(), "skipped": set(),
          "out_by_test": {}, "pkg_fail": False, "raw": out}
    for line in out.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            evnt = json.loads(line)
        except ValueError:
            continue
        act, tst = evnt.get("Action"), evnt.get("Test")
        if act == "fail" and tst is None:
            ev["pkg_fail"] = True
        if tst is None or "/" in tst:
            continue  # package-level events and subtests
        if act == "run":
            ev["ran"].add(tst)
        elif act == "pass":
            ev["passed"].add(tst)
        elif act == "fail":
            ev["failed"].add(tst)
        elif act == "skip":
            ev["skipped"].add(tst)
        if act == "output":
            ev["out_by_test"][tst] = ev["out_by_test"].get(tst, "") + evnt.get("Output", "")
    if "[setup failed]" in out or "setup failed" in out:
        return "setup-failure", rc, round(time.time() - t), ev
    if "build failed" in out or "[build failed]" in out:
        return "compile-failure", rc, round(time.time() - t), ev
    if rc != 0 and rc != 1:
        return "abnormal-exit", rc, round(time.time() - t), ev
    return "ran", rc, round(time.time() - t), ev


def classify(cat, rule, status, rc, ev, expected_pass):
    """Fail-closed verdict from STRUCTURED results. `ev` carries per-test
    run/pass/fail/skip sets and per-test output. Executed failures can
    never become N/A or DETECTED; applicability was decided pre-execution
    by the caller."""
    if status == "timeout":
        return "TIMEOUT", False
    if status == "setup-failure":
        return "SETUP_FAILURE", False
    if status == "compile-failure":
        return "COMPILE_FAILURE", False
    if status == "env-abort":
        return "ENVIRONMENT_ABORT", False
    if status == "abnormal-exit":
        # rc not in {0,1} with otherwise-perfect output: crash / signal /
        # wrapper 124 / usage 2 — never a detection (C3 counterexamples).
        return "ENVIRONMENT_ABORT(abnormal-exit rc=%d)" % rc, False
    ran = ev["ran"] if ev else set()
    if len(ran) == 0:
        return "FAIL(no-target-tests)", False          # C2
    if ev["skipped"]:
        return "FAIL(all-target-tests-skipped)", False  # C1 (any skip)
    if len(ran) != len(ev["passed"] | ev["failed"]):
        return "FAIL(incomplete-run)", False
    if expected_pass:  # negative-control / expected-limitation
        good = rc == 0 and not ev["failed"] and len(ev["passed"]) == 7 and len(ran) == 7
        if not good:
            return "CONTROL-FAILED", False
        return ("NEGATIVE_CONTROL_PASS" if cat == "negative-control"
                else "EXPECTED_LIMITATION"), True
    # attack / existing-control: full attribution contract
    if (rc == 1 and ev["failed"] and len(ran) == 7 and rule is not None
            and any(rule in ev["out_by_test"].get(t, "") for t in ev["failed"])):
        return "DETECTED_EXPECTED_RULE", True
    if ev["failed"]:
        return "UNRELATED_TEST_FAILURE", False          # C7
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
                            "fails": sorted(ev["failed"]) if ev else [],
                            "rule_found_in_failing_test": bool(
                                ev and rule and any(rule in ev["out_by_test"].get(t, "")
                                                    for t in ev["failed"]))})
            line = (f"{name} :: GOOS={GOOS} cat={cat} {verdict} rc={rc} {secs}s "
                    f"ran={len(ev['ran']) if ev else 0} pass={len(ev['passed']) if ev else 0} "
                    f"fail={sorted(ev['failed']) if ev else []} skip={sorted(ev['skipped']) if ev else []} rule={rule}")
            print(line, flush=True)
            log.write(line + "\n")
            if status in ("setup-failure", "compile-failure", "env-abort", "abnormal-exit", "timeout"):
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

    # ---------------- aggregate gate ----------------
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
    # aggregate gate conditions (mission): zero executed rows -> no success;
    # SKIP/N-A/NOT RUN/abnormal never in detection counts (by construction:
    # only DETECTED_EXPECTED_RULE is counted above); consistency: every
    # summary count recomputed from the records must match.
    gate = []
    if summary["executed_rows"] == 0:
        gate.append("no-rows-executed")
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
    if any(r["verdict"].startswith("ENVIRONMENT_ABORT") for r in records):
        gate.append("abnormal-row-present")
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
