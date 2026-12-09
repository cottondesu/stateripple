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

# evaluate <log>: sets passed, failed, skipped and missing (REQUIRE_TESTS names
# without a pass event). Test-level events only: package-level "skip" is go's
# "[no test files]".
evaluate() {
  local log_path=$1 name
  passed=$(grep -c '"Action":"pass","Package":"[^"]*","Test":' "$log_path" || true)
  failed=$(grep -c '"Action":"fail","Package":"[^"]*","Test":' "$log_path" || true)
  skipped=$(grep -c '"Action":"skip","Package":"[^"]*","Test":' "$log_path" || true)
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
    jq -r 'select(.Action=="output" and (.Output | test("^(--- FAIL|FAIL|panic:|\s+\S+\.go:[0-9]+:)"))) | .Output' "$log_path" | head -80 >&2 || true
  else
    tail -n 40 "$log_path" >&2
  fi
}

run_go_test "$log" "$@"
evaluate "$log"
echo "gotest[$label]: go test exit=$status passed=$passed failed=$failed skipped=$skipped elapsed=${elapsed}s log=$log"

# F03-RR-06: rerun once, only after a non-zero go test exit, and never when the
# first run already broke the skip / zero-pass / REQUIRE_TESTS contract.
if [ "$status" -ne 0 ] && [ "${GOTEST_RERUN_ONCE:-}" = 1 ]; then
  if [ "$skipped" -ne 0 ] || [ "$passed" -eq 0 ] || [ -n "$missing" ]; then
    echo "gotest[$label]: contract violation in the first run (skipped=$skipped passed=$passed required-not-passed:\"$missing\"); not rerun (F03-RR-06)" >&2
  else
    first_log="${log%.jsonl}.first-fail.jsonl"
    mv "$log" "$first_log"
    note="gotest[$label]: FIRST FAILURE preserved (F03-RR-06 preserve-first-fail / rerun-once); go test exit=$status; failing tests: $(failing_tests "$first_log" | tr '\n' ';'); first log: $first_log"
    echo "$note" >&2
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
      echo "$note" >>"$GITHUB_STEP_SUMMARY"
    fi
    run_go_test "$log" "$@"
    evaluate "$log"
    echo "gotest[$label]: rerun go test exit=$status passed=$passed failed=$failed skipped=$skipped elapsed=${elapsed}s log=$log (first failure kept in $first_log)"
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
      echo "gotest[$label]: rerun result: exit=$status passed=$passed failed=$failed skipped=$skipped" >>"$GITHUB_STEP_SUMMARY"
    fi
  fi
fi

problems=0

if [ "$status" -ne 0 ]; then
  echo "gotest[$label]: go test failed (exit $status)" >&2
  show_failures "$log"
  problems=$((problems + 1))
fi

if [ "$skipped" -ne 0 ]; then
  echo "gotest[$label]: $skipped test(s) were skipped; skipping is not allowed in CI:" >&2
  grep '"Action":"skip","Package":"[^"]*","Test":' "$log" | sed 's/.*"Package":"\([^"]*\)","Test":"\([^"]*\)".*/  \1 \2/' >&2
  problems=$((problems + 1))
fi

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
