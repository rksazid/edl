#!/bin/sh
# Builds every release file into dist/. Usage: ./build.sh v0.1.0
set -eu
version="${1:-dev}"
rm -rf dist
mkdir dist
for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/arm64 windows/amd64; do
  case "$target" in windows/*) ext=.exe ;; *) ext= ;; esac
  GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.version=$version" -o "dist/edl-${target%/*}-${target#*/}$ext" .
done
cd dist
if command -v sha256sum >/dev/null 2>&1; then sha256sum edl-* > checksums.txt; else shasum -a 256 edl-* > checksums.txt; fi
