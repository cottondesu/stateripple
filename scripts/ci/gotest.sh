#!/usr/bin/env bash
# gotest.sh <label> <go test arguments...>
#
# Runs `go test -json` and turns the result into a gate that cannot be green by
# accident:
#   * any failing test or package, build error or timeout fails (go's own status);
#   * any skipped test fails: a skip is never an acceptable way to pass;
#   * zero passing tests fails (an -run pattern that matches nothing is green in
#     plain `go test`);
#   * every test named in REQUIRE_TESTS (space separated, top-level names) must
#     have passed; with GOTEST_ONLY_REQUIRED=1 only those tests are run.
# The full JSON stream is kept in $RUNNER_TEMP (or $TMPDIR) as gotest-<label>.jsonl.
#
# F03-RR-06 (preserve-first-fail / rerun-once), enabled with GOTEST_RERUN_ONCE=1:
#   * only a non-zero `go test` exit triggers exactly one rerun;
#   * the first run is never erased: its stream is kept as
#     gotest-<label>.first-fail.jsonl, and its failing test names are printed
#     and written to $GITHUB_STEP_SUMMARY;
#   * a skipped test, zero passing tests or a REQUIRE_TESTS violation in the
#     first run is never rerun (and never rescued);
#   * the same checks apply to the rerun.
#
# Named skip allow-list (Owner ruling 2026-12-10), GOTEST_SKIP_ALLOWED: space
# separated "<package>=<top-level test>" entries. A skipped test is allowed
# only when it is exactly that test, or one of its subtests, in exactly that
# package. Allowed skips are reported separately as NOT RUN: they are never
# counted as a pass, never satisfy REQUIRE_TESTS, and neither trigger nor block
# the F03-RR-06 rerun. Every other skipped test still fails, exactly as before.
set -euo pipefail

if [ "$#" -lt 2 ]; then
  echo "usage: gotest.sh <label> <go test arguments...>" >&2
  exit 2
fi
label=$1
shift

# GOTEST_ONLY_REQUIRED=1 runs exactly the REQUIRE_TESTS names, so the -run
# pattern and the list of required tests cannot drift apart.
if [ "${GOTEST_ONLY_REQUIRED:-}" = 1 ]; then
  if [ -z "${REQUIRE_TESTS// /}" ]; then
    echo "gotest[$label]: GOTEST_ONLY_REQUIRED needs REQUIRE_TESTS" >&2
    exit 2
  fi
  names=$(echo $REQUIRE_TESTS | tr -s ' \n' '||')
  set -- -run "^(${names%|})\$" "$@"
fi

log="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/gotest-$label.jsonl"

# run_go_test <log> <go test arguments...>: sets status (go test exit) and elapsed.
run_go_test() {
  local log_path=$1 started
  shift
  started=$(date +%s)
  status=0
  go test -json "$@" >"$log_path" || status=$?
  elapsed=$(($(date +%s) - started))
}

# allowed_skip <package> <test>: succeeds when the skip is covered by an
# exact "<package>=<top-level test>" entry of GOTEST_SKIP_ALLOWED.
allowed_skip() {
  local pkg=$1 test=$2 entry name
  for entry in ${GOTEST_SKIP_ALLOWED:-}; do
    case $entry in
      "$pkg="*) ;;
      *) continue ;;
    esac
    name=${entry#*=}
    if [ "$test" = "$name" ] || [ "${test#"$name"/}" != "$test" ]; then
      return 0
    fi
  done
  return 1
}

# evaluate <log>: sets passed, failed, skipped, allowed_n / allowed (skipped
# tests covered by GOTEST_SKIP_ALLOWED), unexpected_n / unexpected (all other
# skipped tests) and missing (REQUIRE_TESTS names without a pass event).
# Test-level events only: package-level "skip" is go's "[no test files]".
evaluate() {
  local log_path=$1 name pkg test
  passed=$(grep -c '"Action":"pass","Package":"[^"]*","Test":' "$log_path" || true)
  failed=$(grep -c '"Action":"fail","Package":"[^"]*","Test":' "$log_path" || true)
  skipped=$(grep -c '"Action":"skip","Package":"[^"]*","Test":' "$log_path" || true)
  allowed="" allowed_n=0 unexpected="" unexpected_n=0
  skip_list=$({ grep '"Action":"skip","Package":"[^"]*","Test":' "$log_path" || true; } |
    sed 's/.*"Package":"\([^"]*\)","Test":"\([^"]*\)".*/\1 \2/')
  while read -r pkg test; do
    [ -n "$pkg" ] || continue
    if allowed_skip "$pkg" "$test"; then
      allowed="$allowed $pkg=$test"
      allowed_n=$((allowed_n + 1))
    else
      unexpected="$unexpected $pkg=$test"
      unexpected_n=$((unexpected_n + 1))
    fi
  done <<<"$skip_list"
  missing=""
  for name in ${REQUIRE_TESTS:-}; do
    if ! grep -q "\"Action\":\"pass\",\"Package\":\"[^\"]*\",\"Test\":\"$name\"" "$log_path"; then
      missing="$missing $name"
    fi
  done
}

# failing_tests <log>: "<package> <test>" per line (package-only failures included).
failing_tests() {
  local log_path=$1
  if command -v jq >/dev/null 2>&1; then
    jq -r 'select(.Action=="fail") | "\(.Package) \(.Test // "(package)")"' "$log_path" | sort -u || true
  else
    grep '"Action":"fail"' "$log_path" | sed 's/.*"Package":"\([^"]*\)","Test":"\([^"]*\)".*/\1 \2/' | sort -u || true
  fi
}

# show_failures <log>: failing tests and their output; the raw stream stays in the log.
show_failures() {
  local log_path=$1
  if command -v jq >/dev/null 2>&1; then
    jq -r 'select(.Action=="fail") | "FAIL \(.Package) \(.Test // "(package)")"' "$log_path" | sort -u | head -50 >&2 || true
    jq -r 'select(.Action=="output" and (.Output | test("^(--- FAIL|FAIL|panic:|[[:space:]]+[^[:space:]]+\\.go:[0-9]+:)"))) | .Output' "$log_path" | head -80 >&2 || true
  else
    tail -n 40 "$log_path" >&2
  fi
}

run_go_test "$log" "$@"
evaluate "$log"
echo "gotest[$label]: go test exit=$status passed=$passed failed=$failed skipped=$skipped allowed-skipped=$allowed_n unexpected-skipped=$unexpected_n elapsed=${elapsed}s log=$log"

# F03-RR-06: rerun once, only after a non-zero go test exit, and never when the
# first run already broke the skip / zero-pass / REQUIRE_TESTS contract. A skip
# covered by GOTEST_SKIP_ALLOWED is a reported NOT RUN, not a violation.
if [ "$status" -ne 0 ] && [ "${GOTEST_RERUN_ONCE:-}" = 1 ]; then
  if [ "$unexpected_n" -ne 0 ] || [ "$passed" -eq 0 ] || [ -n "$missing" ]; then
    echo "gotest[$label]: contract violation in the first run (unexpected-skipped=$unexpected_n passed=$passed required-not-passed:\"$missing\"); not rerun (F03-RR-06)" >&2
  else
    first_log="${log%.jsonl}.first-fail.jsonl"
    mv "$log" "$first_log"
    note="gotest[$label]: FIRST FAILURE preserved (F03-RR-06 preserve-first-fail / rerun-once); go test exit=$status; failing tests: $(failing_tests "$first_log" | tr '\n' ';'); first log: $first_log"
    echo "$note" >&2
    # Show initial failure even if the one permitted rerun succeeds.
    show_failures "$first_log"
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
      echo "$note" >>"$GITHUB_STEP_SUMMARY"
    fi
    run_go_test "$log" "$@"
    evaluate "$log"
    echo "gotest[$label]: rerun go test exit=$status passed=$passed failed=$failed skipped=$skipped allowed-skipped=$allowed_n unexpected-skipped=$unexpected_n elapsed=${elapsed}s log=$log (first failure kept in $first_log)"
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
      echo "gotest[$label]: rerun result: exit=$status passed=$passed failed=$failed skipped=$skipped allowed-skipped=$allowed_n unexpected-skipped=$unexpected_n" >>"$GITHUB_STEP_SUMMARY"
    fi
  fi
fi

problems=0

if [ "$status" -ne 0 ]; then
  echo "gotest[$label]: go test failed (exit $status)" >&2
  show_failures "$log"
  problems=$((problems + 1))
fi

if [ "$unexpected_n" -ne 0 ]; then
  echo "gotest[$label]: $unexpected_n test(s) were skipped without an allow-list entry; skipping is not allowed in CI:$unexpected" >&2
  problems=$((problems + 1))
fi

# Allowed skips stay visible: reported as NOT RUN, never folded into the pass count.
if [ "$allowed_n" -ne 0 ]; then
  note="gotest[$label]: allowed skip, NOT RUN and not a pass (GOTEST_SKIP_ALLOWED):$allowed"
  echo "$note"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    echo "$note" >>"$GITHUB_STEP_SUMMARY"
  fi
fi
for entry in ${GOTEST_SKIP_ALLOWED:-}; do
  case " $allowed " in
    *" ${entry%%=*}="*) ;;
    *) echo "gotest[$label]: note: allow-list entry matched no skip in this run: $entry" ;;
  esac
done

if [ "$passed" -eq 0 ]; then
  echo "gotest[$label]: no test passed; the package or -run pattern selected nothing" >&2
  problems=$((problems + 1))
fi

for name in $missing; do
  echo "gotest[$label]: required test $name did not pass (missing, failed or not run)" >&2
  problems=$((problems + 1))
done

if [ "$problems" -ne 0 ]; then
  exit 1
fi
echo "gotest[$label]: OK"
