#!/usr/bin/env bash
# Build the release archives and checksums.txt into dist/.
# Usage: scripts/build-release.sh v1.2.3
set -euo pipefail

version=${1:?usage: scripts/build-release.sh vX.Y.Z}
cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os=${target%/*} arch=${target#*/}
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -o "$stage/ghapp" .
  cp README.md "$stage/"
  tar -czf "dist/ghapp_${version}_${os}_${arch}.tar.gz" -C "$stage" ghapp README.md
done

cd dist
if command -v sha256sum >/dev/null; then
  sha256sum ./*.tar.gz
else
  shasum -a 256 ./*.tar.gz
fi | sed 's| \./| |' > checksums.txt
cat checksums.txt
