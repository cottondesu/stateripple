#!/usr/bin/env python3
"""Classifier self-test for mutate-o2a-v4.py — F03-O2A-CLOSURE-01.

Mission counterexamples C1–C10 as FIXED tests, plus the prior round's nine
trials T1–T9 maintained, plus the empty-selection aggregate-gate rejection
(the audit's extra counterexample). Methodology: the audit's own runpy
in-memory subprocess injection (no real mutation, no product execution);
injected outputs are `go test -json` event streams.

  C1  all target tests SKIP (rc0)          -> FAIL(all-target-tests-skipped)
  C2  zero target tests run (rc0)          -> FAIL(no-target-tests)
  C3  abnormal exit rc124/-9/2 with a      -> ENVIRONMENT_ABORT(abnormal-exit)
      perfect-looking rule failure            (never DETECTED)
  C4  TimeoutExpired                       -> TIMEOUT
  C5  go setup failure                     -> SETUP_FAILURE
  C6  compile failure                      -> COMPILE_FAILURE
  C7  unexpected guard rule                -> UNRELATED_TEST_FAILURE
  C8  expected rule fires (rc1, failed     -> DETECTED_EXPECTED_RULE
      test carries the rule)
  C9  FDR-13/linux pre-execution N/A       -> N/A_PLATFORM (executed=false)
  C10 executed FDR-13 timeout              -> TIMEOUT (never N/A)
  E1  empty manifest selection             -> aggregate FAIL(no-rows-executed),
                                             harness exit non-zero
"""
import contextlib, io, json, os, runpy, subprocess, sys, tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
V4 = os.path.join(HERE, "mutate-o2a-v4.py")

NAMES = ["TestSupWaitSequentialStatic", "TestSupWaitPackageWideStatic",
         "TestSupWaitOwnershipStatic", "TestSupWaitR6ReachabilityStatic",
         "TestSupWaitGroupStopAuthStatic", "TestSupWaitSupervisorCutoffStatic",
         "TestSupervisorMirrorCoreLimitStatic"]
FAILNAME = "TestSupWaitOwnershipStatic"
RULE = "R6: assignment to .Pid"
PKG = "example/pkg"


def J(**kw):
    return json.dumps(kw)


def stream(terminal="pass", rule=None, rc=1):
    """Build a go-test -json event stream: all 7 tests run; per `terminal`:
    pass | skip | fail-rule | fail-wrong. Package-level terminal event
    matches rc."""
    lines = []
    for n in NAMES:
        lines.append(J(Action="run", Test=n, Package=PKG))
        if terminal == "pass":
            lines.append(J(Action="output", Test=n, Package=PKG, Output="--- PASS: %s (0.00s)\n" % n))
            lines.append(J(Action="pass", Test=n, Package=PKG, Elapsed=0.01))
        elif terminal == "skip":
            lines.append(J(Action="output", Test=n, Package=PKG, Output="--- SKIP: %s (0.00s)\n" % n))
            lines.append(J(Action="skip", Test=n, Package=PKG, Elapsed=0))
        elif terminal in ("fail-rule", "fail-wrong"):
            if n == FAILNAME:
                msg = RULE if terminal == "fail-rule" else "unrelated failure"
                lines.append(J(Action="output", Test=n, Package=PKG, Output="    guard_test.go:1: %s\n" % msg))
                lines.append(J(Action="output", Test=n, Package=PKG, Output="--- FAIL: %s (0.00s)\n" % n))
                lines.append(J(Action="fail", Test=n, Package=PKG, Elapsed=0.01))
            else:
                lines.append(J(Action="output", Test=n, Package=PKG, Output="--- PASS: %s (0.00s)\n" % n))
                lines.append(J(Action="pass", Test=n, Package=PKG, Elapsed=0.01))
    lines.append(J(Action="fail" if rc != 0 else "pass", Package=PKG, Elapsed=1.0))
    return "\n".join(lines) + "\n"


def fake_run(mode):
    """mode: ('stream', text, rc) | 'timeout' | 'file-not-found'"""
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


TRIALS = [
    # ---- mission C1–C10 ----
    ("C1-all-target-tests-skip",   ("stream-fake", (stream(terminal="skip"), 0)), "attack", "darwin", False, None, "FAIL(all-target-tests-skipped)"),
    ("C1b-negative-all-skip",      ("stream-fake", (stream(terminal="skip"), 0)), "negative-control", "darwin", False, None, "FAIL(all-target-tests-skipped)"),
    ("C2-zero-target-tests",       ("stream-fake", ('{"Action":"output","Package":"%s","Output":"testing: warning: no tests to run\\n"}\n{"Action":"pass","Package":"%s"}\n' % (PKG, PKG), 0)), "attack", "darwin", False, None, "FAIL(no-target-tests)"),
    ("C3a-abnormal-exit-124",      ("stream-fake", (stream(terminal="fail-rule"), 124)), "attack", "darwin", False, None, "ENVIRONMENT_ABORT(abnormal-exit rc=124)"),
    ("C3b-abnormal-exit-sigkill",  ("stream-fake", (stream(terminal="fail-rule"), -9)), "attack", "darwin", False, None, "ENVIRONMENT_ABORT(abnormal-exit rc=-9)"),
    ("C3c-abnormal-exit-2",        ("stream-fake", (stream(terminal="fail-rule"), 2)), "attack", "darwin", False, None, "ENVIRONMENT_ABORT(abnormal-exit rc=2)"),
    ("C4-timeout",                 "timeout", "attack", "darwin", False, None, "TIMEOUT"),
    ("C5-setup-failure",           ("stream-fake", ("FAIL\t%s [setup failed]\nmodule setup unavailable\n" % PKG, 2)), "attack", "darwin", False, None, "SETUP_FAILURE"),
    ("C6-compile-failure",         ("stream-fake", ("FAIL\t%s [build failed]\nundefined: x\n" % PKG, 2)), "attack", "darwin", False, None, "COMPILE_FAILURE"),
    ("C7-wrong-rule",              ("stream-fake", (stream(terminal="fail-wrong"), 1)), "attack", "darwin", False, None, "UNRELATED_TEST_FAILURE"),
    ("C8-expected-rule-fires",     ("stream-fake", (stream(terminal="fail-rule"), 1)), "attack", "darwin", False, None, "DETECTED_EXPECTED_RULE"),
    ("C8b-rule-in-passing-test-only", ("stream-fake", (stream(terminal="pass").replace('--- PASS: %s' % FAILNAME, '    ' + RULE + '\n--- PASS: %s' % FAILNAME) + 'PLACEHOLDER', 1)), "attack", "darwin", False, None, None),  # replaced below
    ("C9-fdr13-linux-preflight-na", None, "fdr13", "linux", False, None, "N/A_PLATFORM"),
    ("C10-executed-fdr13-timeout", "timeout", "fdr13", "linux", True, None, "TIMEOUT"),
    # ---- prior T1–T9 maintained (labels kept; some share C-trial mechanics) ----
    ("T1-expected-rule-failure",   ("stream-fake", (stream(terminal="fail-rule"), 1)), "attack", "darwin", False, None, "DETECTED_EXPECTED_RULE"),
    ("T2-wrong-rule-failure",      ("stream-fake", (stream(terminal="fail-wrong"), 1)), "attack", "darwin", False, None, "UNRELATED_TEST_FAILURE"),
    ("T3-compile-failure",         ("stream-fake", ("FAIL\t%s [build failed]\nundefined: x\n" % PKG, 2)), "attack", "darwin", False, None, "COMPILE_FAILURE"),
    ("T4-timeout",                 "timeout", "attack", "darwin", False, None, "TIMEOUT"),
    ("T5-setup-failure",           ("stream-fake", ("FAIL\t%s [setup failed]\nmodule setup unavailable\n" % PKG, 2)), "attack", "darwin", False, None, "SETUP_FAILURE"),
    ("T6-empty-test-selection",    ("stream-fake", ('{"Action":"output","Package":"%s","Output":"testing: warning: no tests to run\\n"}\n{"Action":"pass","Package":"%s"}\n' % (PKG, PKG), 0)), "attack", "darwin", False, None, "FAIL(no-target-tests)"),
    ("T7-platform-preflight-na",   None, "fdr13", "linux", False, None, "N/A_PLATFORM"),
    ("T8-executed-fdr13-timeout",  "timeout", "fdr13", "linux", True, None, "TIMEOUT"),
    ("T9-missing-go-executable",   "file-not-found", "attack", "darwin", False, None, "ENVIRONMENT_ABORT"),
    # ---- aggregate-gate counterexample (audit's empty-manifest selection) ----
    ("E1-empty-manifest-selection", ("stream-fake", (stream(terminal="pass"), 0)), "attack", "darwin", False, "REGEX_MATCHING_NOTHING", None),
]

# C8b: rule text present ONLY in a PASSING test's output while rc==1 with a
# failing test that does NOT carry the rule -> must NOT be DETECTED.
# Build it explicitly (the string replace above is fragile):
bad = stream(terminal="fail-wrong")
bad = bad.replace('"Output":"    guard_test.go:1: unrelated failure\\n"',
                  '"Output":"    guard_test.go:1: unrelated failure\\n"')
# inject the rule into a passing test's output instead
for i, n in enumerate(NAMES):
    if n != FAILNAME:
        bad = bad.replace('"Output":"--- PASS: %s (0.00s)\\n"' % n,
                          '"Output":"    %s\\n--- PASS: %s (0.00s)\\n"' % (RULE, n))
        break
TRIALS = [t if t[0] != "C8b-rule-in-passing-test-only" else
          (t[0], ("stream-fake", (bad, 1)), "attack", "darwin", False, None, "UNRELATED_TEST_FAILURE")
          for t in TRIALS]


def run_trial(label, mode, row_kind, goos, force_applicable, sel_regex, expected):
    with tempfile.TemporaryDirectory(prefix="o2a4-selftest-") as td:
        sys.argv = ["audit", td, os.path.join(td, "s.log"), os.path.join(td, "s.json")]
        h = runpy.run_path(V4, run_name="audit_import")
        g = h["main"].__globals__
        sp = g["subprocess"]
        g["GOOS"] = goos
        g["SEL"] = __import__("re").compile(sel_regex) if sel_regex else None
        g["LOG"] = os.path.join(td, "s.log")
        g["JSONP"] = os.path.join(td, "s.json")
        if row_kind == "fdr13":
            name = "FDR-13-darwin-syscall9-literal-kill-trap-sig0"
        else:
            name = "SYNTH-" + label
        g["ROWS"] = [(name, [], "attack", RULE, "classifier self-test row")]
        if force_applicable:
            g["PLATFORMS"] = {}
        stdout = io.StringIO()
        harness_rc = None
        exception = None
        try:
            if isinstance(mode, tuple) and mode[0] == "stream-fake":
                sp.run = fake_run(mode[1])
            elif mode is not None:
                sp.run = fake_run(mode)
            with contextlib.redirect_stdout(stdout):
                g["main"]()
        except SystemExit as e:
            harness_rc = e.code
        except Exception as e:
            exception = type(e).__name__ + ": " + str(e)
        finally:
            pass
        payload = json.load(open(g["JSONP"])) if os.path.exists(g["JSONP"]) else None
        return payload, harness_rc, exception, stdout.getvalue(), name


def main():
    log_path, json_path = sys.argv[1], sys.argv[2]
    results = []
    ok = True
    for label, mode, row_kind, goos, force, sel_regex, expected in TRIALS:
        payload, harness_rc, exception, stdout, rowname = run_trial(
            label, mode, row_kind, goos, force, sel_regex, expected)
        if label == "E1-empty-manifest-selection":
            got = payload["rows"][0]["verdict"] if payload and payload.get("rows") else "NO-RECORD"
            gate = payload["summary"]["aggregate_gate"] if payload else "?"
            passed = (got == "NOT_RUN" and payload and payload["summary"]["executed_rows"] == 0
                      and gate.startswith("FAIL(no-rows-executed)") and harness_rc != 0)
            detail = f"verdict={got} executed_rows={payload['summary']['executed_rows'] if payload else '?'} gate={gate} harness_rc={harness_rc}"
        else:
            got = payload["rows"][0]["verdict"] if payload and payload.get("rows") else ("EXCEPTION:" + str(exception) if exception else "NO-RECORD")
            passed = (got == expected)
            if label in ("C9-fdr13-linux-preflight-na", "T7-platform-preflight-na"):
                passed = passed and payload["rows"][0]["executed"] is False
            if label in ("C10-executed-fdr13-timeout", "T8-executed-fdr13-timeout"):
                passed = passed and payload["rows"][0]["executed"] is True and got != "N/A_PLATFORM"
            if label in ("C1-all-target-tests-skip", "C1b-negative-all-skip", "C2-zero-target-tests",
                         "C3a-abnormal-exit-124", "C3b-abnormal-exit-sigkill", "C3c-abnormal-exit-2",
                         "C4-timeout", "C5-setup-failure", "C6-compile-failure",
                         "C7-wrong-rule", "C8b-rule-in-passing-test-only", "E1-empty-manifest-selection"):
                passed = passed and harness_rc != 0  # deviations must block exit 0
            if label in ("C8-expected-rule-fires", "T1-expected-rule-failure"):
                passed = passed and payload["rows"][0].get("rule_found_in_failing_test") is True
            detail = f"verdict={got} harness_rc={harness_rc}"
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
