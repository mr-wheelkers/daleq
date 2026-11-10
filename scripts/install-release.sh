#!/bin/sh
# Installs a prebuilt daleq from a GitHub release: no Go, no checkout. Usage: install-release.sh [TAG]
# (default: the latest release). Installs to $PREFIX/bin (default ~/.local/bin) after checking the binary
# against the release's SHA256SUMS, then restarts the daemon on the new binary; running jobs are unaffected.
#
# Downloads with `gh` when it is installed and signed in (works for private repositories too), otherwise with
# curl from github.com. DALEQ_RELEASE_DIR=DIR takes the files from a local directory instead (for testing).
set -eu
REPO="${DALEQ_REPO:-mr-wheelkers/daleq}"
PREFIX="${PREFIX:-$HOME/.local}"
TAG="${1:-}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "daleq: no prebuilt binary for $(uname -s) from this script; on Windows download daleq_windows_<arch>.exe from https://github.com/$REPO/releases and put it on PATH" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "daleq: no prebuilt binary for $(uname -m)" >&2; exit 1 ;;
esac
file="daleq_${os}_${arch}"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
if [ -n "${DALEQ_RELEASE_DIR:-}" ]; then
  cp "$DALEQ_RELEASE_DIR/$file" "$DALEQ_RELEASE_DIR/SHA256SUMS" "$tmp/"
elif command -v gh >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then
  gh release download ${TAG:+"$TAG"} --repo "$REPO" --pattern "$file" --pattern SHA256SUMS --dir "$tmp"
else
  if [ -n "$TAG" ]; then base="https://github.com/$REPO/releases/download/$TAG"; else base="https://github.com/$REPO/releases/latest/download"; fi
  for f in "$file" SHA256SUMS; do
    curl -fsSL -o "$tmp/$f" "$base/$f" || {
      echo "daleq: could not download $base/$f (a private repository needs \`gh auth login\`; or build from source with scripts/install.sh)" >&2
      exit 1
    }
  done
fi

want=$(awk -v f="$file" '$2 == f || $2 == "*" f { print $1 }' "$tmp/SHA256SUMS")
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$tmp/$file" | awk '{ print $1 }')
else
  got=$(shasum -a 256 "$tmp/$file" | awk '{ print $1 }')
fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "daleq: checksum mismatch for $file (expected ${want:-nothing}, got $got); not installing" >&2
  exit 1
fi

mkdir -p "$PREFIX/bin"
cp "$tmp/$file" "$PREFIX/bin/daleq.new"
chmod 755 "$PREFIX/bin/daleq.new"
mv "$PREFIX/bin/daleq.new" "$PREFIX/bin/daleq"

# Restart the daemon so it runs the new binary; running jobs are unaffected.
home="${DALEQ_HOME:-}"
if [ -z "$home" ]; then
  case "$os" in
    darwin) home="$HOME/Library/Application Support/daleq" ;;
    *) home="${XDG_STATE_HOME:-$HOME/.local/state}/daleq" ;;
  esac
fi
if [ -f "$home/daemon.pid" ]; then kill "$(cat "$home/daemon.pid")" 2>/dev/null || true; fi
echo "installed $PREFIX/bin/daleq ($("$PREFIX/bin/daleq" version))"
case ":$PATH:" in *":$PREFIX/bin:"*) ;; *) echo "note: add $PREFIX/bin to your PATH" ;; esac
