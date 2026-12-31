#!/usr/bin/env bash
# Model-checks formal/epic-lifecycle: one TLC invocation per configuration, in
# a bounded parallel pool with one summary row each. The configurations are
# deduplicated (each covers the axis its header comment names), so none
# re-proves another's state space.
#
# Usage: check.sh [cfg | name]...
#   A name is looked up in this directory (<name>.cfg); a path is used as given.
#   TLC_WORKERS sets the workers per configuration (default 3), and
#   COREX_TLC_TIMEOUT_SEC the per-configuration wall-clock budget (default 180).
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT
trap 'tlc_abort 130' INT
trap 'tlc_abort 143' TERM

tlc_init "$script_dir"
spec="$script_dir/EpicLifecycle.tla"

# Ordered by measured cost, largest first, so the pool keeps every core busy
# to the end instead of tailing off on the smallest configuration.
default_cfgs=(
	EpicLifecycleDeliveryNoOpClose
	EpicLifecycleHandBackSeq3
	EpicLifecycleDeliveryRework
	EpicLifecycleDelivery
	EpicLifecycle
	EpicLifecycleSlots
	EpicLifecycleGrant
	EpicLifecycleDeliveryTwoHandBacks
	EpicLifecycleMultiOpen
	EpicLifecycleDeliveryPlanB
	EpicLifecycleChart
)

cfgs=()
if [ "$#" -gt 0 ]; then
	for arg in "$@"; do
		cfg="$arg"
		if [ ! -f "$cfg" ] && [ -f "$script_dir/$cfg" ]; then
			cfg="$script_dir/$cfg"
		fi
		if [ ! -f "$cfg" ] && [ -f "$script_dir/$cfg.cfg" ]; then
			cfg="$script_dir/$cfg.cfg"
		fi
		if [ ! -f "$cfg" ]; then
			printf 'error: TLC config not found: %s\n' "$arg" >&2
			exit 2
		fi
		cfgs+=("$cfg")
	done
else
	for name in "${default_cfgs[@]}"; do
		cfgs+=("$script_dir/$name.cfg")
	done
fi

n=${#cfgs[@]}
# Measured on 15 cores: 3 workers per configuration is as fast as more (a
# single configuration gains 1.3x from 4 to 12 workers), and running the 11
# configurations 5 at a time fills the machine; 11 at once at 1 worker each is
# slower (69.5s) and so is 3 at 5 workers (54s). TLC's per-state work
# dominates, so each extra JVM adds its own GC threads for little gain.
# TLC_WORKERS overrides the per-configuration worker count.
if [ -n "${TLC_WORKERS:-}" ]; then
	workers="$TLC_WORKERS"
else
	workers=3
	[ "$TLC_CPUS" -lt 6 ] && workers=1
fi
timeout_sec="${COREX_TLC_TIMEOUT_SEC:-180}"
# Pool width: ceil(cpus / 3) configurations at a time (so 3 workers each fill
# the machine), never more than there are configurations. TLC_POOL_WIDTH
# overrides it.
if [ -n "${TLC_POOL_WIDTH:-}" ]; then
	max="$TLC_POOL_WIDTH"
else
	max=$(((TLC_CPUS + 2) / 3))
fi
[ "$max" -lt 1 ] && max=1
[ "$max" -gt "$n" ] && max="$n"

jobs=()
for cfg in "${cfgs[@]}"; do
	label="$(basename "$cfg" .cfg)"
	tlc_job "$label" "$spec" "$cfg" "$workers" "$timeout_sec"
	jobs+=("$TLC_JOB_ID")
done

t0="$(tlc_now)"
status=0
tlc_pool "$max" "${jobs[@]}" || status=$?
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"
printf 'epic-lifecycle: %d configurations, %d at a time, %d worker(s) each, wall %ss\n' \
	"$n" "$max" "$workers" "$wall"
if [ "$status" -ne 0 ]; then
	printf 'FAIL: epic-lifecycle check did not pass\n' >&2
	exit "$status"
fi
printf 'PASS: epic-lifecycle (%d configurations)\n' "$n"
