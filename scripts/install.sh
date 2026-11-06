#!/bin/sh
# Builds daleq and installs it to $PREFIX/bin (default ~/.local/bin). Re-run to update; a running daemon is
# restarted on next use after `daleq` exits (jobs keep running under their supervisors).
set -eu
cd "$(dirname "$0")/.."
PREFIX="${PREFIX:-$HOME/.local}"
mkdir -p "$PREFIX/bin"
go build -trimpath -ldflags "-s -w" -o "$PREFIX/bin/daleq.new" ./cmd/daleq
mv "$PREFIX/bin/daleq.new" "$PREFIX/bin/daleq"
# Restart the daemon so it runs the new binary; running jobs are unaffected.
home="${DALEQ_HOME:-}"
if [ -z "$home" ]; then
  case "$(uname -s)" in
    Darwin) home="$HOME/Library/Application Support/daleq" ;;
    *) home="${XDG_STATE_HOME:-$HOME/.local/state}/daleq" ;;
  esac
fi
if [ -f "$home/daemon.pid" ]; then kill "$(cat "$home/daemon.pid")" 2>/dev/null || true; fi
echo "installed $PREFIX/bin/daleq ($("$PREFIX/bin/daleq" version))"
case ":$PATH:" in *":$PREFIX/bin:"*) ;; *) echo "note: add $PREFIX/bin to your PATH" ;; esac
