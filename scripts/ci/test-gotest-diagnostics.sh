#!/usr/bin/env bash
# Self-test for the go test JSON gate; never invokes the real Go toolchain.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
command -v jq >/dev/null || { echo 'test-gotest-diagnostics: jq required' >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/logs"
# The gate writes its step-summary lines to a private file: the fabricated
# first-failure records of this self-test must never reach the step summary of
# the real CI job.
real_summary=${GITHUB_STEP_SUMMARY:-}

fail() {
  echo "test-gotest-diagnostics: FAIL: $*" >&2
  [ ! -f "$tmp/result" ] || cat "$tmp/result" >&2
  exit 1
}

cat >"$tmp/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1:-}" = test && "${2:-}" = -json ]] || exit 90
n=0
[[ ! -f "$MOCK_GO_STATE" ]] || n=$(cat "$MOCK_GO_STATE")
n=$((n + 1))
printf '%s\n' "$n" > "$MOCK_GO_STATE"
# The gate captures stdout but not stderr: this marks the rerun start in the
# gate's output, so the test can tell what was printed before the rerun.
[[ "$n" = 1 ]] || echo 'MOCK-RERUN-START' >&2
case "$MOCK_GO_SCENARIO" in
  transient|persistent)
    if [[ "$MOCK_GO_SCENARIO" = persistent || "$n" = 1 ]]; then
      # A passing sibling keeps the failing run out of the zero-pass contract
      # (zero passing tests is never rerun), so only the flaky test exercises RR-06.
      printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestStable"}'
      printf '%s\n' '{"Action":"output","Package":"example.org/ci","Test":"TestFlake","Output":"    diagnostics_test.go:12: fabricated failure\n"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci","Test":"TestFlake"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci"}'
      exit 1
    fi
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestFlake"}'
    ;;
  # A failing first run that also breaks the skip / zero-pass / REQUIRE_TESTS
  # contract: RR-06 must not rerun it, although the rerun would have passed.
  fail-skip)
    if [[ "$n" = 1 ]]; then
      printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestStable"}'
      printf '%s\n' '{"Action":"output","Package":"example.org/ci","Test":"TestFlake","Output":"    diagnostics_test.go:12: fabricated failure\n"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci","Test":"TestFlake"}'
      printf '%s\n' '{"Action":"skip","Package":"example.org/ci","Test":"TestUnknown"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci"}'
      exit 1
    fi
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestFlake"}'
    ;;
  fail-zero-pass)
    if [[ "$n" = 1 ]]; then
      printf '%s\n' '{"Action":"output","Package":"example.org/ci","Test":"TestFlake","Output":"    diagnostics_test.go:12: fabricated failure\n"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci","Test":"TestFlake"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci"}'
      exit 1
    fi
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestFlake"}'
    ;;
  fail-required)
    if [[ "$n" = 1 ]]; then
      printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"Stable"}'
      printf '%s\n' '{"Action":"output","Package":"example.org/ci","Test":"TestFlake","Output":"    diagnostics_test.go:12: fabricated failure\n"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci","Test":"TestFlake"}'
      printf '%s\n' '{"Action":"fail","Package":"example.org/ci"}'
      exit 1
    fi
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestMustPass"}'
    ;;
  unexpected-skip)
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestPass"}'
    printf '%s\n' '{"Action":"skip","Package":"example.org/ci","Test":"TestUnknown"}'
    ;;
  allowed-skip)
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestPass"}'
    printf '%s\n' '{"Action":"skip","Package":"example.org/ci","Test":"TestFixture"}'
    ;;
  required-missing)
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci","Test":"TestOther"}'
    ;;
  zero-pass)
    printf '%s\n' '{"Action":"pass","Package":"example.org/ci"}'
    ;;
  *) exit 91 ;;
esac
MOCK
chmod +x "$tmp/bin/go"

run_case() {
  local scenario=$1 expected_rc=$2 expected_calls=$3 extra_env=${4:-} rc=0
  rm -f "$tmp/calls"
  rm -f "$tmp/logs"/gotest-*.jsonl
  : > "$tmp/summary"
  local -a env_args=()
  [[ -z "$extra_env" ]] || env_args+=("$extra_env")
  env -u REQUIRE_TESTS -u GOTEST_SKIP_ALLOWED -u GOTEST_ONLY_REQUIRED \
    PATH="$tmp/bin:$PATH" RUNNER_TEMP="$tmp/logs" \
    MOCK_GO_STATE="$tmp/calls" MOCK_GO_SCENARIO="$scenario" GOTEST_RERUN_ONCE=1 \
    GITHUB_STEP_SUMMARY="$tmp/summary" \
    ${env_args[@]+"${env_args[@]}"} \
    bash "$root/scripts/ci/gotest.sh" "$scenario" ./... >"$tmp/result" 2>&1 || rc=$?
  if [[ "$rc" -ne "$expected_rc" || "$(cat "$tmp/calls")" != "$expected_calls" ]]; then
    cat "$tmp/result" >&2
    echo "test-gotest-diagnostics: $scenario rc=$rc calls=$(cat "$tmp/calls") expected=$expected_rc/$expected_calls" >&2
    exit 1
  fi
}

run_case transient 0 2
grep -Fq 'FIRST FAILURE preserved' "$tmp/result" || fail 'transient: first failure not reported'
grep -Fq 'diagnostics_test.go:12: fabricated failure' "$tmp/result" || fail 'transient: first-failure detail not shown'
# The first-failure detail is printed before the rerun, not only after it.
detail_line=$(grep -n -F 'diagnostics_test.go:12: fabricated failure' "$tmp/result" | head -n 1 | cut -d: -f1 || true)
rerun_line=$(grep -n -F 'MOCK-RERUN-START' "$tmp/result" | head -n 1 | cut -d: -f1 || true)
[ -n "$detail_line" ] && [ -n "$rerun_line" ] && [ "$detail_line" -lt "$rerun_line" ] \
  || fail "transient: first-failure detail is not printed before the rerun (detail line ${detail_line:-none}, rerun start line ${rerun_line:-none})"
[[ -f "$tmp/logs/gotest-transient.first-fail.jsonl" ]] || fail 'transient: first-failure JSON not kept'
jq -s -e 'any(.[]; .Action == "fail" and .Test == "TestFlake")' "$tmp/logs/gotest-transient.first-fail.jsonl" >/dev/null \
  || fail 'transient: first-failure JSON does not hold the failing event'
# A successful rerun does not erase the first-failure record.
grep -Fq 'gotest[transient]: FIRST FAILURE preserved' "$tmp/summary" || fail 'transient: first failure not recorded in the step summary'
grep -Fq 'gotest[transient]: rerun result: exit=0' "$tmp/summary" || fail 'transient: rerun result not recorded in the step summary'
run_case persistent 1 2
[[ -f "$tmp/logs/gotest-persistent.first-fail.jsonl" ]] || fail 'persistent: first-failure JSON not kept'
grep -Fq 'gotest[persistent]: FIRST FAILURE preserved' "$tmp/summary" || fail 'persistent: first failure not recorded in the step summary'
grep -Fq 'gotest[persistent]: rerun result: exit=1' "$tmp/summary" || fail 'persistent: failed rerun result not recorded in the step summary'
# RR-06 guard: a failing first run that broke the contract is never rerun.
run_case fail-skip 1 1
grep -Fq 'not rerun (F03-RR-06)' "$tmp/result" || fail 'failing run with an unexpected skip: not reported as not rerun'
grep -Fq 'unexpected-skipped=1' "$tmp/result" || fail 'failing run with an unexpected skip: skip not reported'
[[ ! -f "$tmp/logs/gotest-fail-skip.first-fail.jsonl" ]] || fail 'failing run with an unexpected skip: a rerun was taken'
run_case fail-zero-pass 1 1
grep -Fq 'not rerun (F03-RR-06)' "$tmp/result" || fail 'failing run with zero passing tests: not reported as not rerun'
grep -Fq 'passed=0 required-not-passed' "$tmp/result" || fail 'failing run with zero passing tests: zero pass not reported'
[[ ! -f "$tmp/logs/gotest-fail-zero-pass.first-fail.jsonl" ]] || fail 'failing run with zero passing tests: a rerun was taken'
run_case fail-required 1 1 REQUIRE_TESTS=TestMustPass
grep -Fq 'not rerun (F03-RR-06)' "$tmp/result" || fail 'failing run with a REQUIRE_TESTS violation: not reported as not rerun'
grep -Fq 'TestMustPass"); not rerun (F03-RR-06)' "$tmp/result" || fail 'failing run with a REQUIRE_TESTS violation: violation not reported'
[[ ! -f "$tmp/logs/gotest-fail-required.first-fail.jsonl" ]] || fail 'failing run with a REQUIRE_TESTS violation: a rerun was taken'
run_case unexpected-skip 1 1
grep -Fq 'skipped without an allow-list entry' "$tmp/result" || fail 'unknown skip did not fail the gate'
run_case required-missing 1 1 REQUIRE_TESTS=TestMustPass
grep -Fq 'required test TestMustPass did not pass' "$tmp/result" || fail 'REQUIRE_TESTS violation did not fail the gate'
run_case zero-pass 1 1
grep -Fq 'no test passed' "$tmp/result" || fail 'zero passing tests did not fail the gate'
run_case allowed-skip 0 1 GOTEST_SKIP_ALLOWED=example.org/ci=TestFixture
grep -Fq 'allowed skip, NOT RUN and not a pass' "$tmp/result" || fail 'allowed skip not recorded as NOT RUN'
# No fabricated gate record may have reached the real step summary.
[ -z "$real_summary" ] || ! grep -Fq 'gotest[transient]' "$real_summary" || fail 'fabricated gate output reached the real step summary'
echo 'test-gotest-diagnostics: PASS (transient, persistent, unknown skip, required, zero pass, allowed skip, RR-06 guard: skip, zero pass, required)'
