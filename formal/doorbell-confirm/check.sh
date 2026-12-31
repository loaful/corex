#!/usr/bin/env bash
# Model-checks formal/doorbell-confirm: the as-built configurations in one
# bounded parallel pool with one summary row each.
#
# Usage: check.sh [--scoped | --unfenced-erase | --unfenced-write | <cfg>]
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT INT TERM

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
	labels=("in-adapter" "codex" "stealth" "chart" "too-wide")
	cfgs=(
		"$script_dir/DoorbellConfirm.cfg"
		"$script_dir/DoorbellConfirmCodex.cfg"
		"$script_dir/DoorbellConfirmStealth.cfg"
		"$script_dir/DoorbellConfirmChart.cfg"
		"$script_dir/DoorbellConfirmTooWide.cfg"
	)
	;;
*)
	labels=("custom")
	cfgs=("$1")
	;;
esac

n=${#cfgs[@]}
# The in-adapter configuration is the suite's cost (1.2M distinct states with
# two temporal-property branches); it gets the cores, and the small
# configurations run beside it with one worker each.
max="$n"
workers_big=$((TLC_CPUS - n))
[ "$workers_big" -lt 1 ] && workers_big=1

jobs=()
for i in "${!cfgs[@]}"; do
	cfg="${cfgs[$i]}"
	if [ ! -f "$cfg" ]; then
		printf 'error: TLC config not found: %s\n' "$cfg" >&2
		exit 2
	fi
	case "${labels[$i]}" in
	in-adapter) w="$workers_big" ;;
	*) w=1 ;;
	esac
	jobs+=("${labels[$i]}|$spec|$cfg|$w|600")
done

t0="$(tlc_now)"
status=0
tlc_pool "$max" "${jobs[@]}" || status=1
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"
printf 'doorbell-confirm: %d configurations, wall %ss\n' "$n" "$wall"
if [ "$status" -ne 0 ]; then
	printf 'FAIL: doorbell-confirm check did not pass\n' >&2
	exit 1
fi
printf 'PASS: doorbell-confirm (%d configurations)\n' "$n"
