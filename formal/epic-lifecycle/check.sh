#!/usr/bin/env bash
# Model-checks formal/epic-lifecycle: one TLC invocation per configuration, in
# a bounded parallel pool with one summary row each. The configurations are
# deduplicated (each covers the axis its header comment names), so none
# re-proves another's state space.
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT INT TERM

tlc_init "$script_dir"
spec="$script_dir/EpicLifecycle.tla"

# Ordered by measured state space, largest first, so the pool keeps every core
# busy to the end instead of tailing off on the smallest configuration.
default_cfgs=(
	EpicLifecycle
	EpicLifecycleHandBackSeq3
	EpicLifecycleDeliveryRework
	EpicLifecycleDeliveryNoOpClose
	EpicLifecycleDeliveryTwoHandBacks
	EpicLifecycleDelivery
	EpicLifecycleMultiOpen
	EpicLifecycleDeliveryPlanB
	EpicLifecycleSlots
	EpicLifecycleGrant
	EpicLifecycleChart
)

cfgs=()
if [ "$#" -gt 0 ]; then
	cfgs=("$@")
else
	for name in "${default_cfgs[@]}"; do
		cfgs+=("$script_dir/$name.cfg")
	done
fi

n=${#cfgs[@]}
# Measured on 15 cores: 4 configurations at 3 workers each is the fastest
# split (22.5s, against 69.5s at 11x1 and 54s at 5x3). TLC's per-state work
# dominates, so more concurrent JVMs buy nothing and each one adds its own
# GC threads.
workers=3
[ "$TLC_CPUS" -lt 6 ] && workers=1
max=$(((TLC_CPUS + 1) / 4))
[ "$max" -lt 1 ] && max=1
[ "$max" -gt "$n" ] && max="$n"

jobs=()
for cfg in "${cfgs[@]}"; do
	if [ ! -f "$cfg" ]; then
		printf 'error: TLC config not found: %s\n' "$cfg" >&2
		exit 2
	fi
	label="$(basename "$cfg" .cfg)"
	jobs+=("$label|$spec|$cfg|$workers|180")
done

t0="$(tlc_now)"
status=0
tlc_pool "$max" "${jobs[@]}" || status=1
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"
printf 'epic-lifecycle: %d configurations, %d at a time, %d worker(s) each, wall %ss\n' \
	"$n" "$max" "$workers" "$wall"
if [ "$status" -ne 0 ]; then
	printf 'FAIL: epic-lifecycle check did not pass\n' >&2
	exit 1
fi
printf 'PASS: epic-lifecycle (%d configurations)\n' "$n"
