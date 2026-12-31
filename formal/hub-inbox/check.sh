#!/usr/bin/env bash
# Model-checks formal/hub-inbox: both configurations in one bounded parallel
# pool with one summary row each.
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=../lib/tlc.sh
. "$script_dir/../lib/tlc.sh"
trap tlc_cleanup EXIT
trap 'tlc_abort 130' INT
trap 'tlc_abort 143' TERM

tlc_init "$script_dir"
spec="$script_dir/HubInboxRelay.tla"

labels=("hub-inbox-operator-intact" "hub-inbox-operator-sidecar-fault")
cfgs=(
	"$script_dir/HubInboxRelay.cfg"
	"$script_dir/HubInboxRelaySidecarFault.cfg"
)

n=${#cfgs[@]}
max="$n"
workers=1

jobs=()
for i in "${!cfgs[@]}"; do
	tlc_job "${labels[$i]}" "$spec" "${cfgs[$i]}" "$workers" 300
	jobs+=("$TLC_JOB_ID")
done

t0="$(tlc_now)"
status=0
tlc_pool "$max" "${jobs[@]}" || status=$?
wall="$(tlc_elapsed "$t0" "$(tlc_now)")"
if [ "$status" -ne 0 ]; then
	printf 'hub-inbox formal check FAILED (see formal/hub-inbox/FINDINGS.md, wall %ss).\n' "$wall" >&2
	exit "$status"
fi
printf 'hub-inbox formal check PASSED: all %d configurations verified cleanly (wall %ss).\n' "$n" "$wall"
