#!/bin/sh
# Installs a prebuilt daleq from a GitHub release: no Go, no checkout. Usage: install-release.sh [TAG]
# (default: the latest release). Installs to $PREFIX/bin (default ~/.local/bin), then stops the running daemon so
# the next call starts one on the new binary; running jobs are unaffected.
#
# Downloads with `gh` when it is installed and signed in (works for private repositories too), falling back to
# curl from github.com. DALEQ_RELEASE_DIR=DIR takes the files from a local directory instead (for testing).
#
# What is checked before installing:
# - Integrity, always: the binary must match its line in the release's SHA256SUMS. That file comes from the same
#   release, so this catches a broken download, not a tampered release.
# - Provenance, when `gh` is installed and signed in: `gh attestation verify` checks that GitHub's build provenance
#   attestation for this exact binary was signed for the mr-wheelkers/daleq repository by its build.yml workflow,
#   whatever DALEQ_REPO says. A binary without a valid attestation is refused, except from releases made before
#   daleq published attestations (listed in UNATTESTED_TAGS), or with DALEQ_ALLOW_UNATTESTED=1.
# Without gh, only the checksum is checked, and the script says so.
set -eu
REPO="${DALEQ_REPO:-mr-wheelkers/daleq}"
SIGNER="mr-wheelkers/daleq"
UNATTESTED_TAGS="v0.1.0"
PREFIX="${PREFIX:-$HOME/.local}"
TAG="${1:-}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "daleq: no prebuilt binary for $(uname -s) from this script; on Windows download daleq_windows_<arch>.exe from https://github.com/$REPO/releases and put it on PATH (see docs/install.md for updating)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "daleq: no prebuilt binary for $(uname -m)" >&2; exit 1 ;;
esac
file="daleq_${os}_${arch}"

have_gh=
if command -v gh >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then have_gh=1; fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

download_gh() {
  # Resolve "latest" to its tag first: the attestation check needs to know which release this is.
  if [ -z "$TAG" ]; then
    TAG=$(gh release view --repo "$REPO" --json tagName --jq .tagName) || return 1
  fi
  gh release download "$TAG" --repo "$REPO" --pattern "$file" --pattern SHA256SUMS --dir "$tmp" --clobber
}

download_curl() {
  if [ -n "$TAG" ]; then base="https://github.com/$REPO/releases/download/$TAG"; else base="https://github.com/$REPO/releases/latest/download"; fi
  for f in "$file" SHA256SUMS; do
    curl -fsSL -o "$tmp/$f" "$base/$f" || {
      echo "daleq: could not download $base/$f (a private repository needs \`gh auth login\`; or build from source with scripts/install.sh)" >&2
      return 1
    }
  done
}

if [ -n "${DALEQ_RELEASE_DIR:-}" ]; then
  cp "$DALEQ_RELEASE_DIR/$file" "$DALEQ_RELEASE_DIR/SHA256SUMS" "$tmp/"
elif [ -n "$have_gh" ] && download_gh; then
  :
else
  if [ -n "$have_gh" ]; then echo "daleq: gh could not download the release; trying curl" >&2; fi
  download_curl || exit 1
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

if [ -n "${DALEQ_RELEASE_DIR:-}" ]; then
  echo "note: installing from $DALEQ_RELEASE_DIR: checksum checked, provenance not checked" >&2
elif [ -z "$have_gh" ]; then
  echo "note: checksum checked; build provenance not checked (install gh and run \`gh auth login\` to check it)" >&2
elif gh attestation verify "$tmp/$file" --repo "$SIGNER" --signer-workflow "$SIGNER/.github/workflows/build.yml" \
  >"$tmp/attestation.log" 2>&1; then
  echo "verified: $file ${TAG:+($TAG) }was built by $SIGNER's build workflow (GitHub build provenance)" >&2
else
  case " $UNATTESTED_TAGS " in
    *" ${TAG:-none} "*)
      echo "note: $TAG was released before daleq published build provenance; checksum checked only" >&2 ;;
    *)
      if [ "${DALEQ_ALLOW_UNATTESTED:-}" = 1 ]; then
        echo "warning: no valid build provenance for $file ${TAG:+($TAG)}; installing anyway (DALEQ_ALLOW_UNATTESTED=1)" >&2
      else
        cat "$tmp/attestation.log" >&2
        echo "daleq: $file ${TAG:+($TAG) }has no valid build provenance from $SIGNER; not installing (set DALEQ_ALLOW_UNATTESTED=1 to install on the checksum alone)" >&2
        exit 1
      fi ;;
  esac
fi

mkdir -p "$PREFIX/bin"
cp "$tmp/$file" "$PREFIX/bin/daleq.new"
chmod 755 "$PREFIX/bin/daleq.new"
mv "$PREFIX/bin/daleq.new" "$PREFIX/bin/daleq"

# Stop the daemon so the next call starts one on the new binary; running jobs are unaffected. daleq stop asks the
# daemon for its pid over its socket, and never signals a stale pid left in daemon.pid by a crash or a reboot.
"$PREFIX/bin/daleq" stop >/dev/null || echo "note: could not stop the running daemon; run \`daleq stop\`" >&2
echo "installed $PREFIX/bin/daleq ($("$PREFIX/bin/daleq" version))"
case ":$PATH:" in *":$PREFIX/bin:"*) ;; *) echo "note: add $PREFIX/bin to your PATH" ;; esac
