#!/usr/bin/env bash
# Model-checks formal/adopt-lease-fencing: AdoptLease, QuarantineFencing, and
# LeadSingleSeat in one bounded parallel pool with one summary row each.
#
# AdoptLease is the suite's whole cost (30.6M distinct states), so it gets the
# machine's cores and runs alongside the two small specs instead of before
# them. An argument is a module name (its <Module>.cfg) or the path of another
# .cfg for a module, such as an expected-failing replay
# (AdoptLeaseMovedFinish.cfg); a .cfg is checked against the module whose name
# begins its file name.
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT
trap 'tlc_abort 130' INT
trap 'tlc_abort 143' TERM

tlc_init "$script_dir"

modules=("AdoptLease" "QuarantineFencing" "LeadSingleSeat")

args=("$@")
if [ "${#args[@]}" -eq 0 ]; then
	args=("AdoptLease" "QuarantineFencing" "LeadSingleSeat")
fi

# AdoptLease is registered first so the pool starts it before the small specs.
jobs=()
for arg in "${args[@]}"; do
	if [[ "$arg" == *.cfg ]]; then
		cfg="$arg"
		if [ ! -f "$cfg" ] && [ -f "$script_dir/$(basename "$arg")" ]; then
			cfg="$script_dir/$(basename "$arg")"
		fi
		spec=""
		for m in "${modules[@]}"; do
			if [[ "$(basename "$cfg" .cfg)" == "$m"* ]]; then
				spec="$m"
			fi
		done
		if [ -z "$spec" ]; then
			printf 'error: no module for config %s\n' "$arg" >&2
			exit 2
		fi
		label="$(basename "$cfg" .cfg)"
	else
		spec="$arg"
		cfg="$script_dir/${spec}.cfg"
		label="$spec"
	fi
	tla="$script_dir/${spec}.tla"
	if [ ! -f "$tla" ] || [ ! -f "$cfg" ]; then
		printf 'error: missing spec or config for %s (%s, %s)\n' "$arg" "$tla" "$cfg" >&2
		exit 2
	fi
	workers=1
	if [ "$label" = "AdoptLease" ]; then
		workers=$((TLC_CPUS - 2))
		[ "$workers" -lt 1 ] && workers=1
	fi
	tlc_job "$label" "$tla" "$cfg" "$workers" 3600
	jobs+=("$TLC_JOB_ID")
done

n=${#jobs[@]}
max="$TLC_CPUS"
[ "$max" -gt "$n" ] && max="$n"
[ "$max" -lt 1 ] && max=1

t0="$(tlc_now)"
status=0
tlc_pool "$max" "${jobs[@]}" || status=$?
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"
printf 'adopt-lease-fencing: %d configurations, wall %ss\n' "$n" "$wall"
if [ "$status" -ne 0 ]; then
	printf 'FAIL: adopt-lease-fencing check did not pass\n' >&2
	# This suite reports any failing configuration as 1, as it did before the
	# pool: a replay of AdoptLeaseMovedFinish.cfg answers 1, not TLC's 12.
	exit 1
fi
printf 'PASS: adopt-lease-fencing (%d configurations)\n' "$n"
