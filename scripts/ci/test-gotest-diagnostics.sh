#!/usr/bin/env bash
# Self-test for the go test JSON gate; never invokes the real Go toolchain.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
command -v jq >/dev/null || { echo 'test-gotest-diagnostics: jq required' >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/logs"

cat >"$tmp/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1:-}" = test && "${2:-}" = -json ]] || exit 90
n=0
[[ ! -f "$MOCK_GO_STATE" ]] || n=$(cat "$MOCK_GO_STATE")
n=$((n + 1))
printf '%s\n' "$n" > "$MOCK_GO_STATE"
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
  local -a env_args=()
  [[ -z "$extra_env" ]] || env_args+=("$extra_env")
  env -u REQUIRE_TESTS -u GOTEST_SKIP_ALLOWED -u GOTEST_ONLY_REQUIRED \
    PATH="$tmp/bin:$PATH" RUNNER_TEMP="$tmp/logs" \
    MOCK_GO_STATE="$tmp/calls" MOCK_GO_SCENARIO="$scenario" GOTEST_RERUN_ONCE=1 \
    ${env_args[@]+"${env_args[@]}"} \
    bash "$root/scripts/ci/gotest.sh" "$scenario" ./... >"$tmp/result" 2>&1 || rc=$?
  if [[ "$rc" -ne "$expected_rc" || "$(cat "$tmp/calls")" != "$expected_calls" ]]; then
    cat "$tmp/result" >&2
    echo "test-gotest-diagnostics: $scenario rc=$rc calls=$(cat "$tmp/calls") expected=$expected_rc/$expected_calls" >&2
    exit 1
  fi
}

run_case transient 0 2
grep -Fq 'FIRST FAILURE preserved' "$tmp/result"
grep -Fq 'diagnostics_test.go:12: fabricated failure' "$tmp/result"
[[ -f "$tmp/logs/gotest-transient.first-fail.jsonl" ]]
jq -s -e 'any(.[]; .Action == "fail" and .Test == "TestFlake")' "$tmp/logs/gotest-transient.first-fail.jsonl" >/dev/null
run_case persistent 1 2
[[ -f "$tmp/logs/gotest-persistent.first-fail.jsonl" ]]
run_case unexpected-skip 1 1
grep -Fq 'skipped without an allow-list entry' "$tmp/result"
run_case required-missing 1 1 REQUIRE_TESTS=TestMustPass
grep -Fq 'required test TestMustPass did not pass' "$tmp/result"
run_case zero-pass 1 1
grep -Fq 'no test passed' "$tmp/result"
run_case allowed-skip 0 1 GOTEST_SKIP_ALLOWED=example.org/ci=TestFixture
grep -Fq 'allowed skip, NOT RUN and not a pass' "$tmp/result"
echo 'test-gotest-diagnostics: PASS (transient, persistent, unknown skip, required, zero pass, allowed skip)'
