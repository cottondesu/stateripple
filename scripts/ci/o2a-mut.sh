#!/usr/bin/env bash
# o2a-mut.sh — Option 2a tiers (F-03), unchanged harnesses and fixed inputs.
#
# Runs the accepted Option 2a tools that live in tools/o2a, byte for byte:
#   * classifier selftests: classifier-selftest-v6.py (53 cases) and
#     classifier-selftest-v4.py (runpy injection, no product execution);
#   * mutation tiers: mutate-o2a-v6.py (final accepted, 73-case corpus) and
#     mutate-o2a-v4.py (compatibility harness), each on a fresh pristine copy
#     of this checkout that has no .git directory.
# Any non-zero harness exit fails. Nothing is published or written back to the
# repository; outputs stay under $RUNNER_TEMP (or $TMPDIR).
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
work="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/o2a"
pristine="$work/pristine"
out="$work/out"

rm -rf "$work"
mkdir -p "$out"

stage() {
  rm -rf "$pristine"
  mkdir -p "$pristine"
  ( cd "$root" && tar -cf - --exclude=./.git --exclude=./.audit --exclude=./.serena \
      --exclude=./.DS_Store --exclude=./.omx --exclude=./.mandala --exclude=./bin . ) \
    | ( cd "$pristine" && tar -xf - )
}

unset GOFLAGS GOEXPERIMENT GOWORK
os=$(uname -s | tr 'A-Z' 'a-z')

echo "GO $(go version)"
echo "OS $(uname -srm)"
echo "harness sha256:"
( cd "$root/tools/o2a" && shasum -a 256 mutate-o2a-v6.py classifier-selftest-v6.py \
    mutate-o2a-v4.py classifier-selftest-v4.py 2>/dev/null \
  || sha256sum mutate-o2a-v6.py classifier-selftest-v6.py mutate-o2a-v4.py classifier-selftest-v4.py )

for v in v6 v4; do
  echo "== classifier selftest $v"
  status=0
  python3 -I "$root/tools/o2a/classifier-selftest-$v.py" "$out/selftest-$v.log" "$out/selftest-$v.json" || status=$?
  tail -n 3 "$out/selftest-$v.log" || true
  if [ "$status" -ne 0 ]; then
    echo "o2a: classifier selftest $v FAILED (rc=$status)" >&2
    exit 1
  fi
done

rc_all=0
for v in v6 v4; do
  echo "== mutation tier $v (O2A_GOOS=$os)"
  stage
  status=0
  O2A_GOOS="$os" python3 -I "$root/tools/o2a/mutate-o2a-$v.py" "$pristine" \
    "$out/mutation-$os-$v.log" "$out/mutation-$os-$v.json" || status=$?
  echo "o2a: mutation $v rc=$status"
  tail -n 120 "$out/mutation-$os-$v.log" || true
  if [ "$status" -ne 0 ]; then
    rc_all=1
  fi
done

if [ "$rc_all" -ne 0 ]; then
  echo "o2a: a mutation tier failed; see the lines above (MISS / BUILD-FAIL / abort are never green)" >&2
  exit 1
fi
echo "o2a: OK (selftest v6 + v4, mutation v6 + v4 on $os)"
