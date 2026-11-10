#!/bin/sh
# Cross-compiles daleq into dist/ for every supported platform, with a SHA256SUMS file. No cgo, so one machine
# builds them all: daleq_<os>_<arch> (daleq_windows_<arch>.exe on Windows).
set -eu
cd "$(dirname "$0")/.."
rm -rf dist
mkdir -p dist
for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do
  os=${target%/*}
  arch=${target#*/}
  out="dist/daleq_${os}_${arch}"
  [ "$os" = windows ] && out="$out.exe"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w" -o "$out" ./cmd/daleq
done
cd dist
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum daleq_* > SHA256SUMS
else
  shasum -a 256 daleq_* > SHA256SUMS
fi
ls -l
