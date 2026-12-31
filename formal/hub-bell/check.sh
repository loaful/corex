#!/usr/bin/env bash
# Model-checks formal/hub-bell: the as-built configurations must pass, and
# each negative control must violate the one property it names, proving that
# property can fail. All eleven run in one bounded parallel pool.
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT INT TERM

tlc_init "$script_dir"
spec="$script_dir/HubBell.tla"

# "label|cfg|pass" or "label|cfg|violation|Property".
plan=(
	"hub-bell|HubBell.cfg|pass"
	"hub-bell-quiet|HubBellQuiet.cfg|pass"
	"hub-bell-two-entries|HubBellTwoEntries.cfg|pass"
	"hub-bell-project|HubBellProject.cfg|pass"
	"no-attempt-control|HubBellNoAttempt.cfg|violation|NoSecondTargetWhileFirstLive"
	"no-notice-control|HubBellNoNotice.cfg|violation|HeardOrShown"
	"last-spoken-control|HubBellLastSpoken.cfg|violation|OnlyTheOwnerIsRung"
	"closed-silent-control|HubBellClosedSilent.cfg|violation|HeardOrShown"
	"mark-failed-control|HubBellMarkFailed.cfg|violation|RecordedMeansShown"
	"two-takers-control|HubBellTwoTakers.cfg|violation|OneTakerGetsIt"
	"wrong-holder-control|HubBellWrongHolder.cfg|violation|OnlyTheHolderIsRung"
)

n=${#plan[@]}
# The three as-built configurations that search a large state space run one
# per third of the cores; the quiet one and the seven negative controls are
# small and share what is left.
workers_big=$((TLC_CPUS / 3))
[ "$workers_big" -lt 1 ] && workers_big=1
max=3

jobs=()
for entry in "${plan[@]}"; do
	IFS='|' read -r label cfg _ <<<"$entry"
	case "$label" in
	hub-bell | hub-bell-project | hub-bell-two-entries) w="$workers_big" ;;
	*) w=1 ;;
	esac
	jobs+=("$label|$spec|$script_dir/$cfg|$w|600")
done

t0="$(tlc_now)"
tlc_run_jobs "$max" "${jobs[@]}"
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"

failures=0
passes=0
controls=0
for entry in "${plan[@]}"; do
	IFS='|' read -r label cfg kind prop <<<"$entry"
	tlc_result "$label"
	out="$TLC_TMP/out-$label"
	if [ "$kind" = "pass" ]; then
		passes=$((passes + 1))
		if [ "$tlc_verdict" != "pass" ]; then
			printf 'FAIL: %s (%s)\n' "$label" "$tlc_verdict" >&2
			tlc_fail_detail "$label"
			failures=$((failures + 1))
		else
			printf 'PASS: %s\n' "$label"
		fi
		continue
	fi
	controls=$((controls + 1))
	# TLC does not name a violated temporal property, so a control that
	# expects one must list no other property.
	listed="$(sed -n '/^PROPERTIES/,$p' "$script_dir/$cfg" | sed '1d' | tr -d ' \n')"
	if grep -q "Invariant ${prop} is violated" "$out" ||
		{ [ "$listed" = "$prop" ] && grep -q 'Temporal properties were violated' "$out"; }; then
		printf 'PASS: %s violates %s as designed\n' "$label" "$prop"
	else
		printf 'FAIL: %s was meant to violate %s (verdict=%s)\n' "$label" "$prop" "$tlc_verdict" >&2
		tlc_fail_detail "$label"
		failures=$((failures + 1))
	fi
done

if [ "$failures" -ne 0 ]; then
	printf 'hub-bell formal check FAILED: %d configuration(s) did not behave as designed (wall %ss).\n' \
		"$failures" "$wall" >&2
	exit 1
fi
printf 'hub-bell formal check PASSED: %d configurations verified, %d negative controls fail as designed (wall %ss).\n' \
	"$passes" "$controls" "$wall"
