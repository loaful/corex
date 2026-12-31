#!/usr/bin/env bash
# Model-checks formal/hub-bell: the as-built configurations must pass, and
# each negative control must violate the one property it names, proving that
# property can fail. All seventeen (ten positive, seven controls) run in one
# bounded parallel pool.
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT
trap 'tlc_abort 130' INT
trap 'tlc_abort 143' TERM

tlc_init "$script_dir"
spec="$script_dir/HubBell.tla"

# "label|cfg|pass" or "label|cfg|violation|Property", largest first so the
# pool starts the two full-product searches and the two mixed-fault liveness
# checks before the small ones.
plan=(
	"hub-bell|HubBell.cfg|pass"
	"hub-bell-project|HubBellProject.cfg|pass"
	"hub-bell-liveness-crash|HubBellLivenessCrash.cfg|pass"
	"hub-bell-liveness-notice|HubBellLivenessNotice.cfg|pass"
	"hub-bell-liveness-notice-retry|HubBellLivenessNoticeRetry.cfg|pass"
	"hub-bell-project-liveness-crash|HubBellProjectLivenessCrash.cfg|pass"
	"hub-bell-project-liveness-notice|HubBellProjectLivenessNotice.cfg|pass"
	"hub-bell-project-liveness-notice-retry|HubBellProjectLivenessNoticeRetry.cfg|pass"
	"hub-bell-two-entries|HubBellTwoEntries.cfg|pass"
	"no-notice-control|HubBellNoNotice.cfg|violation|HeardOrShown"
	"closed-silent-control|HubBellClosedSilent.cfg|violation|HeardOrShown"
	"no-attempt-control|HubBellNoAttempt.cfg|violation|NoSecondTargetWhileFirstLive"
	"last-spoken-control|HubBellLastSpoken.cfg|violation|OnlyTheOwnerIsRung"
	"mark-failed-control|HubBellMarkFailed.cfg|violation|RecordedMeansShown"
	"two-takers-control|HubBellTwoTakers.cfg|violation|OneTakerGetsIt"
	"wrong-holder-control|HubBellWrongHolder.cfg|violation|OnlyTheHolderIsRung"
	"hub-bell-quiet|HubBellQuiet.cfg|pass"
)

n=${#plan[@]}
# The two full-product configurations run at one worker per third of the cores;
# the two mixed-fault liveness checks at 3 workers each; the small liveness
# checks, the quiet one and the seven negative controls at one worker.
workers_big=$((TLC_CPUS / 3))
[ "$workers_big" -lt 1 ] && workers_big=1
# Eight configurations run at once: the two full-bounds invariant searches at
# workers_big each, and the four liveness checks at one worker each (TLC
# checks liveness on one thread, so extra workers only add idle JVMs).
max=7

jobs=()
ids=()
for i in "${!plan[@]}"; do
	IFS='|' read -r label cfg _ <<<"${plan[$i]}"
	case "$label" in
	hub-bell | hub-bell-project) w="$workers_big" ;;
	hub-bell-liveness-crash | hub-bell-project-liveness-crash) w=3 ;;
	hub-bell-liveness-notice-retry | hub-bell-project-liveness-notice-retry) w=2 ;;
	*) w=1 ;;
	esac
	tlc_job "$label" "$spec" "$script_dir/$cfg" "$w" 600
	ids+=("$TLC_JOB_ID")
done

t0="$(tlc_now)"
tlc_run_jobs "$max" "${ids[@]}"
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"

failures=0
passes=0
controls=0
for i in "${!plan[@]}"; do
	IFS='|' read -r label cfg kind prop <<<"${plan[$i]}"
	id="${ids[$i]}"
	tlc_result "$id"
	out="$TLC_TMP/out-$id"
	if [ "$kind" = "pass" ]; then
		passes=$((passes + 1))
		if [ "$tlc_verdict" != "pass" ]; then
			printf 'FAIL: %s (%s)\n' "$label" "$tlc_verdict" >&2
			tlc_fail_detail "$id"
			failures=$((failures + 1))
		else
			printf 'PASS: %s\n' "$label"
		fi
		continue
	fi
	controls=$((controls + 1))
	# TLC does not name a violated temporal property, so a control that
	# expects one must list no other property. A control only counts when the
	# run ended in a violation: a timeout or an error is not a witness.
	matched=0
	if [ "$tlc_verdict" = "violation" ]; then
		if [ "$tlc_violated" = "$prop" ]; then
			matched=1
		elif [ -z "$tlc_violated" ]; then
			listed="$(sed -n '/^PROPERTIES/,$p' "$script_dir/$cfg" | sed '1d' | tr -d ' \n')"
			if [ "$listed" = "$prop" ] && grep -q 'Temporal properties were violated' "$out"; then
				matched=1
			fi
		fi
	fi
	if [ "$matched" = "1" ]; then
		printf 'PASS: %s violates %s as designed\n' "$label" "$prop"
	else
		printf 'FAIL: %s was meant to violate %s (verdict=%s, violated=%s)\n' \
			"$label" "$prop" "$tlc_verdict" "${tlc_violated:-none}" >&2
		tlc_fail_detail "$id"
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
