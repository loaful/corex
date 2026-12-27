#!/usr/bin/env bash
# Builds the release files into dist/: corex_<X.Y.Z>_<os>_<arch>.tar.gz for
# each platform, holding corex, README.md and LICENSE, and SHA256SUMS over
# them. The Homebrew formula takes the files by these names.
#
#   VERSION=vX.Y.Z scripts/dist.sh
set -euo pipefail
cd "$(dirname "$0")/.."

[[ ${VERSION:-} =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "dist: VERSION=${VERSION:-} is not vX.Y.Z" >&2; exit 2; }

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
export COPYFILE_DISABLE=1 # no AppleDouble files from macOS's tar
rm -rf dist
mkdir dist
cp README.md LICENSE "$stage/"
for platform in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os=${platform%/*} arch=${platform#*/}
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-X main.buildVersion=$VERSION" -o "$stage/corex" ./cmd/corex
  tar -C "$stage" -czf "dist/corex_${VERSION#v}_${os}_${arch}.tar.gz" corex README.md LICENSE
done
cd dist
shasum -a 256 corex_*.tar.gz >SHA256SUMS
cat SHA256SUMS
