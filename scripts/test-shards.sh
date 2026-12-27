#!/usr/bin/env bash
# Runs the tests of some packages in several processes at once, for packages
# whose tests run one after the other and mostly wait. Every top-level test,
# Example and Fuzz target runs in exactly one process, a new one included.
#
#   scripts/test-shards.sh SHARDS "PACKAGE..." [go test flags]
#
# When a process ends, prints the output of the tests that failed in it and
# each skipped test with its reason. Exits 1 when a process failed. The tests
# get an empty state directory. Works with the Bash 3.2 of macOS.
set -euo pipefail

[ $# -ge 2 ] || { sed -n '2,10s/^# \{0,1\}//p' "$0" >&2; exit 2; }
shards=$1
[[ $shards =~ ^[1-9][0-9]?$ ]] || { echo "test-shards: SHARDS is a number from 1 to 99, not \"$shards\"" >&2; exit 2; }
read -ra packages <<<"$(tr '\n' ' ' <<<"$2")"
shift 2

work=$(mktemp -d "${TMPDIR:-/tmp}/test-shards.XXXXXX")
trap 'rm -rf "$work"' EXIT
export COREX_HOME="$work/state"

go test "$@" -list . "${packages[@]}" >"$work/list" || { cat "$work/list" >&2; exit 1; }
grep -E '^(Test|Example|Fuzz)' "$work/list" | sort -u >"$work/names" || { echo "test-shards: no tests in ${packages[*]}" >&2; exit 1; }

# Leaves of `go test -v` what a reader needs: all that belongs to no passed
# test. A test's lines are held until its result; one that never got a result
# (a panic, a timeout) is printed at the end.
report='
/^=== RUN   [^\/]*$/ { held = ""; open = 1 }
/^ *--- SKIP: / { skipped = skipped $3 ": " reason "\n" }
/^ +[^ ]+\.go:[0-9]+: / { reason = $0; sub(/^ +/, "", reason) }
/^--- (PASS|SKIP): / { held = ""; open = 0; next }
/^--- FAIL: / { printf "%s%s\n", held, $0; held = ""; open = 0; next }
open { held = held $0 "\n"; next }
/^(PASS$|=== | +--- (PASS|SKIP): )/ { next }
{ print }
END { printf "%s", held; n = split(skipped, s, "\n"); for (i = 1; i < n; i++) print "skipped " s[i] }
'

pids=()
for ((i = 0; i < shards; i++)); do
  names=$(awk -v n="$shards" -v i="$i" 'NR % n == i' "$work/names" | paste -sd '|' -)
  [ -n "$names" ] || continue
  go test "$@" -count=1 -v -run "^($names)\$" "${packages[@]}" >"$work/$i.log" 2>&1 &
  pids+=("$i:$!")
done

failed=0
for entry in "${pids[@]}"; do
  code=0
  wait "${entry#*:}" || code=$?
  awk "$report" "$work/${entry%%:*}.log"
  [ "$code" -eq 0 ] || failed=1
done
count() { cat "$work"/*.log | grep -c "^--- $1: " || true; }
echo "test-shards: $(count PASS) tests passed, $(count SKIP) skipped, $(count FAIL) failed in ${#pids[@]} processes"
exit "$failed"
