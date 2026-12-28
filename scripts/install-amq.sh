#!/usr/bin/env bash
# Installs the amq that the full suite runs on a Linux machine of GitHub's
# into DIR: one pinned release, whose archive must have the checksum below.
# Take a new version's from the release's checksums.txt.
#
#   scripts/install-amq.sh DIR
set -euo pipefail

version=0.302.0
sha256=d50001cb4a991b87aa00f108db11597e168c1fa9b2a1d658e2b42f0d5a8cf6f0 # linux_amd64

[ $# -eq 1 ] || { sed -n '2,6s/^# \{0,1\}//p' "$0" >&2; exit 2; }
[ "$(uname -sm)" = "Linux x86_64" ] || { echo "install-amq: only for Linux x86_64, this is $(uname -sm)" >&2; exit 2; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 3 -o "$work/amq.tar.gz" \
  "https://github.com/avivsinai/agent-message-queue/releases/download/v$version/amq_${version}_linux_amd64.tar.gz"
echo "$sha256  $work/amq.tar.gz" | sha256sum -c -
mkdir -p "$1"
tar -C "$1" -xzf "$work/amq.tar.gz" amq
"$1/amq" --no-update-check --version
