#!/usr/bin/env bash
# Model-checks formal/doorbell-confirm: the as-built configurations in one
# bounded parallel pool with one summary row each. A configuration that does
# not pass exits with TLC's own status, so a replay (--unfenced-erase,
# --unfenced-write) answers the code a serial TLC invocation would have.
#
# Usage: check.sh [--scoped | --unfenced-erase | --unfenced-write | <cfg>]
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT
trap 'tlc_abort 130' INT
trap 'tlc_abort 143' TERM

tlc_init "$script_dir"
spec="$script_dir/DoorbellConfirm.tla"

case "${1:-}" in
--unfenced-erase)
	labels=("unfenced-erase")
	cfgs=("$script_dir/DoorbellConfirmUnfencedErase.cfg")
	;;
--unfenced-write)
	labels=("unfenced-write")
	cfgs=("$script_dir/DoorbellConfirmUnfencedWrite.cfg")
	;;
"" | --scoped)
	# Largest first: in-adapter, frozen-osc, codex, too-wide, stealth, chart.
	labels=("in-adapter" "frozen-osc" "codex" "too-wide" "stealth" "chart")
	cfgs=(
		"$script_dir/DoorbellConfirm.cfg"
		"$script_dir/DoorbellConfirmFrozenOSC.cfg"
		"$script_dir/DoorbellConfirmCodex.cfg"
		"$script_dir/DoorbellConfirmTooWide.cfg"
		"$script_dir/DoorbellConfirmStealth.cfg"
		"$script_dir/DoorbellConfirmChart.cfg"
	)
	;;
*)
	labels=("custom")
	cfgs=("$1")
	;;
esac

for cfg in "${cfgs[@]}"; do
	if [ ! -f "$cfg" ]; then
		printf 'error: TLC config not found: %s\n' "$cfg" >&2
		exit 2
	fi
done

n=${#cfgs[@]}
# The in-adapter configuration is the suite's cost (1.2M distinct states with
# two temporal-property branches); it gets the cores, and the small
# configurations run beside it with one worker each.
max="$n"
workers_big=$((TLC_CPUS - n))
[ "$workers_big" -lt 1 ] && workers_big=1

jobs=()
for i in "${!cfgs[@]}"; do
	w=1
	if [ "${labels[$i]}" = "in-adapter" ]; then
		w="$workers_big"
	fi
	tlc_job "${labels[$i]}" "$spec" "${cfgs[$i]}" "$w" 600
	jobs+=("$TLC_JOB_ID")
done

t0="$(tlc_now)"
status=0
tlc_pool "$max" "${jobs[@]}" || status=$?
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"
printf 'doorbell-confirm: %d configurations, wall %ss\n' "$n" "$wall"
if [ "$status" -ne 0 ]; then
	printf 'FAIL: doorbell-confirm check did not pass\n' >&2
	exit "$status"
fi
printf 'PASS: doorbell-confirm (%d configurations)\n' "$n"
