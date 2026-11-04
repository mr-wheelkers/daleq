#!/bin/sh
# Builds taskd and installs it to $PREFIX/bin (default ~/.local/bin). Re-run to update; a running daemon is
# restarted on next use after `taskd` exits (jobs keep running under their supervisors).
set -eu
cd "$(dirname "$0")/.."
PREFIX="${PREFIX:-$HOME/.local}"
mkdir -p "$PREFIX/bin"
go build -trimpath -ldflags "-s -w" -o "$PREFIX/bin/taskd.new" ./cmd/taskd
mv "$PREFIX/bin/taskd.new" "$PREFIX/bin/taskd"
# Restart the daemon so it runs the new binary; running jobs are unaffected.
home="${TASKD_HOME:-}"
if [ -z "$home" ]; then
  case "$(uname -s)" in
    Darwin) home="$HOME/Library/Application Support/taskd" ;;
    *) home="${XDG_STATE_HOME:-$HOME/.local/state}/taskd" ;;
  esac
fi
if [ -f "$home/daemon.pid" ]; then kill "$(cat "$home/daemon.pid")" 2>/dev/null || true; fi
echo "installed $PREFIX/bin/taskd ($("$PREFIX/bin/taskd" version))"
case ":$PATH:" in *":$PREFIX/bin:"*) ;; *) echo "note: add $PREFIX/bin to your PATH" ;; esac
