#!/usr/bin/env bash
# check-release-pin.sh SHA256SUMS <MESSAGE
#
# Checks that a release publishes the files that were approved: the SHA-256 of
# SHA256SUMS must be the one that the message of the final tag pins. The pin is
# asset_manifest_sha256 in the one JSON line of the message's first paragraph,
# under the tag's name. The release notes after it pin nothing.
#
# Exits 1 when the two differ and when the message pins nothing, 2 on a usage
# error. Needs jq. Works with the Bash 3.2 of macOS.
set -euo pipefail

die() { echo "refused: $*" >&2; exit 1; }
[ $# -eq 1 ] || { echo "usage: check-release-pin.sh SHA256SUMS <MESSAGE" >&2; exit 2; }
[ -f "$1" ] || die "there is no $1"

head=$(awk '/^[[:space:]]*$/ { exit } /^\{/' <<<"$(cat)")
pin=$(jq -ser 'select(length == 1) | .[0].asset_manifest_sha256 | strings | select(test("\\A[0-9a-f]{64}\\z"))' <<<"$head" 2>/dev/null) ||
	die "the tag's message pins no SHA-256 of SHA256SUMS: the line under the tag's name must be {\"asset_manifest_sha256\":\"<64 hex digits>\"}, other keys allowed"

if command -v sha256sum >/dev/null; then sum=(sha256sum); else sum=(shasum -a 256); fi
has=$("${sum[@]}" <"$1" | cut -d' ' -f1)
[ "$has" = "$pin" ] || die "$1 has the SHA-256 $has, and the tag pins $pin: these are not the files that were approved"
echo "$1 is the one the tag pins: $pin"
