#!/usr/bin/env python3
"""Classifier self-test for mutate-o2a-v6.py — F03-O2A03-INDEP5-01 (event identity & lifecycle)
plus the maintained v5 trial set.

Mission trials N1–N17, the audit's eleven original counterexamples re-run
against v5 (must all be rejected), and the prior C/T/E trial set
maintained. Methodology: runpy in-memory injection (audit's own); the
synthetic streams follow the real `go test -json` event structure
(run/output/terminal per test, package-level terminal last, hierarchical
child names "Parent/child").
"""
import contextlib, io, json, os, re, runpy, subprocess, sys, tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
V5 = os.path.join(HERE, "mutate-o2a-v6.py")  # v6 harness (name kept for minimal diff)

NAMES = ['TestSupWaitSequentialStatic', 'TestSupWaitPackageWideStatic',
         'TestSupWaitOwnershipStatic', 'TestSupWaitR6ReachabilityStatic',
         'TestSupWaitGroupStopAuthStatic', 'TestSupWaitSupervisorCutoffStatic',
         'TestSupervisorMirrorCoreLimitStatic']
PKG = 'github.com/cottondesu/stateripple/internal/adapters'
RULE = 'R6: assignment to .Pid'
FAILNAME = NAMES[2]
FPKG = "example.invalid/other"  # foreign package for multi-package trials
PARENT = NAMES[3]
CHILD = PARENT + '/o2a-parenthesized-generic-call-clean'


def e(act, name=None, **kw):
    d = dict(Action=act, Package=kw.pop("Package", PKG))
    d.update(kw)
    if name is not None:
        d['Test'] = name
    return d


def events(fail=False, skip=None, names=None, child=None, pkg_terminal=None):
    """Build an event list. child: None | ('skip',) | ('run-only',) |
    ('terminal-only',). pkg_terminal: override/append final event."""
    out = []
    for n in (NAMES if names is None else names):
        out.append(e('run', n))
        if skip == 'all' or skip == n:
            out.extend([e('output', n, Output='skip injected\n'), e('skip', n)])
        elif fail and n == FAILNAME:
            out.extend([e('output', n, Output=RULE + '\n'), e('fail', n)])
        else:
            out.append(e('pass', n))
        if n == PARENT and child is not None:
            if 'skip' in child:
                out.extend([e('run', CHILD), e('skip', CHILD)])
            elif 'run-only' in child:
                out.append(e('run', CHILD))
            elif 'terminal-only' in child:
                out.append(e('pass', CHILD))
    out.append(e(pkg_terminal or ('fail' if fail else 'pass')))
    return out


def stream(ev):
    return ''.join(json.dumps(x) + '\n' for x in ev)


def healthy():
    return stream(events())


def healthy_fail_rule():
    return stream(events(fail=True))


def fake_run(mode):
    import subprocess as sp
    if mode == "timeout":
        def raiser(*a, **kw):
            raise sp.TimeoutExpired(a[0], 900)
        return raiser
    if mode == "file-not-found":
        def raiser(*a, **kw):
            raise FileNotFoundError("synthetic missing Go executable")
        return raiser
    text, rc = mode
    return lambda *a, **kw: sp.CompletedProcess(a[0], rc, stdout=text, stderr="")


def ev_stream_with(terminals_extra=None, foreign_terminal_last=False, omit_target_terminal=False,
                   foreign_test_same_name=None, foreign_child=None, target_two_terminals=False):
    """Base: healthy rule-failure stream (attack shape). Modifiers compose the EID/VALID cases."""
    out = []
    for n in NAMES:
        out.append(e("run", n))
        if n == FAILNAME:
            out.append(e("output", n, Output=RULE + "\n"))
            out.append(e("fail", n))
        else:
            out.append(e("pass", n))
    if terminals_extra:
        for n, act in terminals_extra:
            out.append(e(act, n))
    if foreign_test_same_name:
        out.append(e("run", foreign_test_same_name, Package=FPKG))
        out.append(e("pass", foreign_test_same_name, Package=FPKG))
    if foreign_child:
        out.append(e("run", foreign_child, Package=FPKG))
        out.append(e("pass", foreign_child, Package=FPKG))
    if not omit_target_terminal:
        out.append(e("fail"))
    if target_two_terminals:
        out.append(e("pass"))
    if foreign_terminal_last:
        out.append(e("fail", Package=FPKG))
    return stream(out)


def eid03_stream():
    """Target-package child run under PARENT; same-name child pass in a
    FOREIGN package (the audit's EID-03 shape); target terminal present."""
    out = []
    for n in NAMES:
        out.append(e("run", n))
        if n == FAILNAME:
            out.append(e("output", n, Output=RULE + "\n"))
            out.append(e("fail", n))
        elif n == PARENT:
            out.append(e("run", CHILD))
            out.append(e("pass", CHILD, Package=FPKG))
            out.append(e("pass", n))
        else:
            out.append(e("pass", n))
    out.append(e("fail"))
    return stream(out)


def valid_interleave_stream():
    """All-pass stream; a same-name test completes in a FOREIGN package
    before the TARGET package's own pass terminal (valid: the required set
    is complete in the target; foreign events neither gate nor fill)."""
    out = []
    for n in NAMES:
        out.append(e("run", n))
        out.append(e("pass", n))
    out.append(e("run", NAMES[6], Package=FPKG))
    out.append(e("pass", NAMES[6], Package=FPKG))
    out.append(e("pass"))
    return stream(out)


def valid_child_stream():
    """All-pass negative stream with a COMPLETE target-package child."""
    out = []
    for n in NAMES:
        out.append(e("run", n))
        if n == PARENT:
            out.append(e("run", CHILD))
            out.append(e("pass", CHILD))
            out.append(e("pass", n))
        else:
            out.append(e("pass", n))
    out.append(e("pass"))
    return stream(out)


# (label, mode-or-None, category, goos, force_applicable, sel_regex, rowname, expected-verdict, expect_rc_nonzero)
TRIALS = [
    # ---- mission N1–N17 ----
    ("N1-all-required-skip",        (stream(events(skip='all')), 0), "attack", "darwin", False, None, None, "FAIL(all-target-tests-skipped", True),
    ("N2-required-child-skip",      (stream(events(child=('skip',))), 0), "negative-control", "darwin", False, None, None, "FAIL(required-child-skipped", True),
    ("N3-child-run-missing",        (stream(events(child=('terminal-only',))), 0), "negative-control", "darwin", False, None, None, "FAIL(child-terminal-without-run", True),
    ("N4-child-terminal-missing",   (stream(events(child=('run-only',))), 0), "negative-control", "darwin", False, None, None, "FAIL(unfinished-required-child", True),
    ("N5-required-name-substituted", (stream(events(names=NAMES[:-1] + ['TestSupWaitReplacementStatic'])), 0), "negative-control", "darwin", False, None, None, "FAIL(required-test-set-mismatch", True),
    ("N6-count-match-names-differ", (stream(events(names=['TestSupWaitBogus%dStatic' % i for i in range(7)])), 0), "negative-control", "darwin", False, None, None, "FAIL(required-test-set-mismatch", True),
    ("N7-malformed-json",           (healthy() + '{"Action": invalid}\n', 0), "negative-control", "darwin", False, None, None, "FAIL(json-stream-invalid", True),
    ("N8-truncated-last-line",      (healthy() + '{"Action":"pass",', 0), "negative-control", "darwin", False, None, None, "FAIL(json-stream-invalid", True),
    ("N9-required-terminal-missing", (stream(events()[:-3][:-1] if False else [x for x in events() if not (x.get('Test') == NAMES[6] and x.get('Action') in ('pass', 'fail'))]), 0), "negative-control", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),
    ("N10-rule-in-passing-test",    None, "attack", "darwin", False, None, None, None, None),  # built below
    ("N11a-rc124",                  (healthy_fail_rule(), 124), "attack", "darwin", False, None, None, "ENVIRONMENT_ABORT(abnormal-exit rc=124)", True),
    ("N11b-rc2",                    (healthy_fail_rule(), 2), "attack", "darwin", False, None, None, "ENVIRONMENT_ABORT(abnormal-exit rc=2)", True),
    ("N11c-rc-minus9",              (healthy_fail_rule(), -9), "attack", "darwin", False, None, None, "ENVIRONMENT_ABORT(abnormal-exit rc=-9)", True),
    ("N12-legitimate-detection",    (healthy_fail_rule(), 1), "attack", "darwin", False, None, None, "DETECTED_EXPECTED_RULE", False),
    ("N13-row-fail-aggregate-fail", (stream(events(skip='all')), 0), "attack", "darwin", False, None, None, "FAIL(all-target-tests-skipped", True),
    ("N14-zero-rows-executed",      (healthy(), 0), "attack", "darwin", False, "REGEX_MATCHING_NOTHING", None, "NOT_RUN", True),
    ("N15-all-not-run",             (healthy(), 0), "attack", "darwin", False, "^NO-SUCH-ROW$", None, "NOT_RUN", True),
    ("N16-fdr13-preflight-na",      None, "attack", "linux", False, None, "FDR-13-darwin-syscall9-literal-kill-trap-sig0", "N/A_PLATFORM", "skip"),
    ("N17-executed-fdr13-timeout",  "timeout", "attack", "linux", True, None, "FDR-13-darwin-syscall9-literal-kill-trap-sig0", "TIMEOUT", True),
    # ---- the audit's eleven original counterexamples, re-run on v5 ----
    ("A1-child-skip-parent-pass",   (stream(events(child=('skip',))), 0), "negative-control", "darwin", False, None, None, "FAIL(required-child-skipped", True),
    ("A2-unfinished-child",         (stream(events(child=('run-only',))), 0), "negative-control", "darwin", False, None, None, "FAIL(unfinished-required-child", True),
    ("A3-wrong-seven-names",        (stream(events(names=['TestSupWaitBogus%dStatic' % i for i in range(7)])), 0), "negative-control", "darwin", False, None, None, "FAIL(required-test-set-mismatch", True),
    ("A4-run-terminal-mismatch",    None, "negative-control", "darwin", False, None, None, None, None),  # built below
    ("A5-duplicate-run",            None, "negative-control", "darwin", False, None, None, "FAIL(duplicate-run-event", True),  # built below
    ("A6-duplicate-terminal",       None, "negative-control", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),  # built below
    ("A7-malformed-after-success",  (healthy() + '{"Action": invalid}\n', 0), "negative-control", "darwin", False, None, None, "FAIL(json-stream-invalid", True),
    ("A8-truncated-after-success",  (healthy() + '{"Action":"pass",', 0), "negative-control", "darwin", False, None, None, "FAIL(json-stream-invalid", True),
    ("A9-missing-package-terminal", (stream(events()[:-1]), 0), "negative-control", "darwin", False, None, None, "FAIL(json-stream-invalid", True),
    ("A10-attack-malformed-json",   (healthy_fail_rule() + '{invalid}\n', 1), "attack", "darwin", False, None, None, "FAIL(json-stream-invalid", True),
    ("A11-attack-missing-name",     (stream(events(fail=True, names=NAMES[:-1] + ['TestSupWaitReplacementStatic'])), 1), "attack", "darwin", False, None, None, "FAIL(required-test-set-mismatch", True),
    # ---- prior C/T/E set maintained ----
    ("C1-all-skip-attack",          (stream(events(skip='all')), 0), "attack", "darwin", False, None, None, "FAIL(all-target-tests-skipped", True),
    ("C1b-all-skip-negative",       (stream(events(skip='all')), 0), "negative-control", "darwin", False, None, None, "FAIL(all-target-tests-skipped", True),
    ("C2-zero-target-tests",        ('{"Action":"pass","Package":"%s"}\n' % PKG, 0), "attack", "darwin", False, None, None, "FAIL(required-test-set-mismatch", True),
    ("C4-timeout",                  "timeout", "attack", "darwin", False, None, None, "TIMEOUT", True),
    ("C5-setup-failure",            ("FAIL\t%s [setup failed]\nmodule setup unavailable\n" % PKG, 2), "attack", "darwin", False, None, None, "SETUP_FAILURE", True),
    ("C6-compile-failure",          ("FAIL\t%s [build failed]\nundefined: x\n" % PKG, 2), "attack", "darwin", False, None, None, "COMPILE_FAILURE", True),
    ("C7-wrong-rule",               (stream([e('output', x['Test'], Output='unrelated failure\n') if x.get('Action') == 'output' and x.get('Test') == FAILNAME and False else x for x in events(fail=True)]).replace(RULE, 'unrelated failure'), 1), "attack", "darwin", False, None, None, "UNRELATED_TEST_FAILURE", True),
    ("C8-expected-rule",            (healthy_fail_rule(), 1), "attack", "darwin", False, None, None, "DETECTED_EXPECTED_RULE", False),
    ("C9-fdr13-preflight",          None, "attack", "linux", False, None, "FDR-13-darwin-syscall9-literal-kill-trap-sig0", "N/A_PLATFORM", "skip"),
    ("C10-executed-fdr13-timeout",  "timeout", "attack", "linux", True, None, "FDR-13-darwin-syscall9-literal-kill-trap-sig0", "TIMEOUT", True),
    ("T9-missing-go-executable",    "file-not-found", "attack", "darwin", False, None, None, "ENVIRONMENT_ABORT", True),
    ("E1-empty-selection",          (healthy(), 0), "attack", "darwin", False, "^NO-SUCH-ROW$", None, "NOT_RUN", True),
    # ---- v6 EID trials: terminal lifecycle uniqueness (EID-01 variants) ----
    ("EID01a-fail-then-pass",       (ev_stream_with(terminals_extra=[(FAILNAME, "pass")]), 1), "attack", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),
    ("EID01b-pass-then-fail",       (ev_stream_with(terminals_extra=[(NAMES[0], "fail")]), 1), "attack", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),
    ("EID01c-skip-then-pass",       (ev_stream_with(terminals_extra=[(NAMES[0], "skip")]), 0), "negative-control", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),
    ("EID01d-fail-fail-duplicate",  (ev_stream_with(terminals_extra=[(FAILNAME, "fail")]), 1), "attack", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),
    ("EID01e-pass-pass-duplicate",  (ev_stream_with(terminals_extra=[(NAMES[0], "pass")]), 0), "negative-control", "darwin", False, None, None, "FAIL(event-lifecycle-invalid", True),
    ("EID02-foreign-pkg-terminal",  (ev_stream_with(omit_target_terminal=True, foreign_terminal_last=True), 1), "attack", "darwin", False, None, None, "FAIL(target-package-terminal-missing", True),
    ("EID02b-target-terminal-not-unique", (ev_stream_with(target_two_terminals=True), 1), "attack", "darwin", False, None, None, "FAIL(target-package-terminal-not-unique", True),
    ("EID03-foreign-child-terminal", "EID03-STREAM", "attack", "darwin", False, None, None, "FAIL(unfinished-required-child", True),
    # ---- v6 valid streams (must NOT be rejected) ----
    ("VALID-multi-package-samename", (ev_stream_with(foreign_test_same_name=NAMES[6]), 1), "attack", "darwin", False, None, None, "DETECTED_EXPECTED_RULE", False),
    ("VALID-foreign-lifecycle-interleaved", "VALIDINTERLEAVE-STREAM", "negative-control", "darwin", False, None, None, "NEGATIVE_CONTROL_PASS", False),
    ("VALID-proper-child-terminal", "VALIDCHILD-STREAM", "negative-control", "darwin", False, None, None, "NEGATIVE_CONTROL_PASS", False),
]

# ---- build the new streams ----
FPKG = "example.invalid/other"



# ---- streams that need explicit construction ----
# N10: rule ONLY in a passing test's output; the failed test carries other text
b = events(fail=True)
for x in b:
    if x.get('Action') == 'output':
        x['Output'] = 'unrelated failure\n'
for x in b:
    if x.get('Action') == 'pass' and x.get('Test') == NAMES[0]:
        x['Output'] = '    ' + RULE + '\n'
        break
TRIALS = [t if t[0] != "N10-rule-in-passing-test" else
          (t[0], (stream(b), 1), "attack", "darwin", False, None, None, "UNRELATED_TEST_FAILURE", True)
          for t in TRIALS]
# A4: NAMES[0] runs, but its terminal is attributed to a replacement name
b = events()
b[1] = e('pass', 'TestSupWaitReplacementStatic')
TRIALS = [t if t[0] != "A4-run-terminal-mismatch" else
          (t[0], (stream(b), 0), "negative-control", "darwin", False, None, None, "FAIL(", True)
          for t in TRIALS]
# A5: duplicate run event for NAMES[0]
b = events()
b.insert(1, e('run', NAMES[0]))
TRIALS = [t if t[0] != "A5-duplicate-run" else
          (t[0], (stream(b), 0), "negative-control", "darwin", False, None, None, t[7], True)
          for t in TRIALS]
# A6: duplicate terminal event for NAMES[0]
b = events()
b.insert(2, e('pass', NAMES[0]))
TRIALS = [t if t[0] != "A6-duplicate-terminal" else
          (t[0], (stream(b), 0), "negative-control", "darwin", False, None, None, t[7], True)
          for t in TRIALS]
# C7 clean build: fail events with unrelated text only
b = events(fail=True)
for x in b:
    if x.get('Action') == 'output':
        x['Output'] = 'unrelated failure\n'
TRIALS = [t if t[0] != "C7-wrong-rule" else
          (t[0], (stream(b), 1), "attack", "darwin", False, None, None, "UNRELATED_TEST_FAILURE", True)
          for t in TRIALS]


def run_trial(label, mode, cat, goos, force, sel_regex, rowname, expected):
    with tempfile.TemporaryDirectory(prefix="o2a5-selftest-") as td:
        sys.argv = ["audit", td, os.path.join(td, "s.log"), os.path.join(td, "s.json")]
        h = runpy.run_path(V5, run_name="audit_import")
        g = h["main"].__globals__
        sp = g["subprocess"]
        g["GOOS"] = goos
        g["SEL"] = re.compile(sel_regex) if sel_regex else None
        g["LOG"] = os.path.join(td, "s.log")
        g["JSONP"] = os.path.join(td, "s.json")
        g["ROWS"] = [(rowname or ("SYNTH-" + label), [], cat,
                      RULE if cat == "attack" else None, "v5 classifier self-test row")]
        if force:
            g["PLATFORMS"] = {}
        stdout = io.StringIO()
        harness_rc = None
        exception = None
        try:
            if mode == "VALIDINTERLEAVE-STREAM":
                sp.run = fake_run((valid_interleave_stream(), 0))
            elif mode == "EID03-STREAM":
                sp.run = fake_run((eid03_stream(), 1))
            elif mode == "VALIDCHILD-STREAM":
                sp.run = fake_run((valid_child_stream(), 0))
            elif mode is not None:
                sp.run = fake_run(mode)
            with contextlib.redirect_stdout(stdout):
                g["main"]()
        except SystemExit as ex:
            harness_rc = ex.code
        except Exception as ex:
            exception = type(ex).__name__ + ": " + str(ex)
        payload = json.load(open(g["JSONP"])) if os.path.exists(g["JSONP"]) else None
        return payload, harness_rc, exception


def main():
    log_path, json_path = sys.argv[1], sys.argv[2]
    results = []
    ok = True
    for label, mode, cat, goos, force, sel_regex, rowname, expected, rc_nonzero in TRIALS:
        payload, harness_rc, exception = run_trial(label, mode, cat, goos, force, sel_regex, rowname, expected)
        rows = payload.get("rows", []) if payload else []
        if label in ("N13-row-fail-aggregate-fail",):
            got = rows[0]["verdict"] if rows else "NO-RECORD"
            gate = payload["summary"]["aggregate_gate"] if payload else "?"
            passed = (got.startswith("FAIL(") and gate.startswith("FAIL(") and harness_rc != 0
                      and "deviations" in gate)
            detail = f"verdict={got} gate={gate} rc={harness_rc}"
        elif label in ("N14-zero-rows-executed", "N15-all-not-run", "E1-empty-selection"):
            got = rows[0]["verdict"] if rows else "NO-RECORD"
            gate = payload["summary"]["aggregate_gate"] if payload else "?"
            passed = (got == "NOT_RUN" and payload and payload["summary"]["executed_rows"] == 0
                      and gate.startswith("FAIL(no-rows-executed") and harness_rc != 0)
            detail = f"verdict={got} executed={payload['summary']['executed_rows'] if payload else '?'} gate={gate} rc={harness_rc}"
        else:
            got = rows[0]["verdict"] if rows else ("EXCEPTION:" + str(exception) if exception else "NO-RECORD")
            if expected and (expected.startswith("FAIL(") or expected.endswith("(")):
                passed = got.startswith(expected.rstrip("(")) or got.startswith(expected)
            else:
                passed = (got == expected)
            if label in ("N16-fdr13-preflight", "C9-fdr13-preflight"):
                passed = passed and rows and rows[0]["executed"] is False
            if label in ("N17-executed-fdr13-timeout", "C10-executed-fdr13-timeout"):
                passed = passed and rows and rows[0]["executed"] is True and got != "N/A_PLATFORM"
            if label in ("N12-legitimate-detection", "C8-expected-rule"):
                passed = passed and rows[0].get("rule_found_in_failing_test") is True
            if rc_nonzero is True:
                passed = passed and harness_rc != 0
            elif rc_nonzero is False:
                passed = passed and harness_rc == 0
            # rc_nonzero == "skip": no exit-code assertion
            detail = f"verdict={got} rc={harness_rc}"
        if not passed:
            ok = False
        results.append({"trial": label, "expected": expected, "actual": got,
                        "harness_rc": harness_rc, "pass": passed, "detail": detail})
        print(f"{label}: {detail} => {'PASS' if passed else 'FAIL'}", flush=True)
    verdict = "SELFTEST-PASS" if ok else "SELFTEST-FAIL"
    print(verdict, flush=True)
    open(log_path, "w").write(
        "\n".join(f"{r['trial']}: {r['detail']} => {'PASS' if r['pass'] else 'FAIL'}" for r in results)
        + "\n" + verdict + "\n")
    json.dump({"trials": results, "verdict": verdict}, open(json_path, "w"), indent=1)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
