#!/bin/sh
# Builds daleq and installs it to $PREFIX/bin (default ~/.local/bin). Re-run to update: it stops the running
# daemon so the next call starts one on the new binary (jobs keep running under their supervisors).
set -eu
cd "$(dirname "$0")/.."
PREFIX="${PREFIX:-$HOME/.local}"
mkdir -p "$PREFIX/bin"
go build -trimpath -ldflags "-s -w" -o "$PREFIX/bin/daleq.new" ./cmd/daleq
mv "$PREFIX/bin/daleq.new" "$PREFIX/bin/daleq"
# daleq stop asks the daemon for its pid over its socket, and never signals a stale pid left in daemon.pid by a
# crash or a reboot.
"$PREFIX/bin/daleq" stop >/dev/null || echo "note: could not stop the running daemon; run \`daleq stop\`" >&2
echo "installed $PREFIX/bin/daleq ($("$PREFIX/bin/daleq" version))"
case ":$PATH:" in *":$PREFIX/bin:"*) ;; *) echo "note: add $PREFIX/bin to your PATH" ;; esac
