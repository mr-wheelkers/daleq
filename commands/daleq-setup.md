---
description: Install or update the daleq binary that this plugin's MCP server and hook run
allowed-tools: Bash(daleq version:*), Bash(daleq ping:*), Bash(daleq doctor:*), Bash(uname:*), Bash(sh "${CLAUDE_PLUGIN_ROOT}/scripts/install-release.sh"), Bash(sh ${CLAUDE_PLUGIN_ROOT}/scripts/install-release.sh)
---

Install daleq for the user. This plugin's files are in `${CLAUDE_PLUGIN_ROOT}`. If that text still reads
literally as `${CLAUDE_PLUGIN_ROOT}`, find the plugin's folder with `ls -d ~/.claude/plugins/cache/*/daleq/*/` and use
the newest one.

1. On macOS or Linux, run exactly `sh "${CLAUDE_PLUGIN_ROOT}/scripts/install-release.sh"`, with no arguments (that
   exact command is pre-approved). It downloads the prebuilt binary for this machine from the latest GitHub release,
   checks it against the release's checksums, and its build provenance when `gh` is signed in, installs it to
   `~/.local/bin/daleq` and stops the old daemon. No Go is needed. If it refuses a binary for lack of build
   provenance, show the user its message and stop; do not retry with `DALEQ_ALLOW_UNATTESTED`.
2. If that fails because no release could be downloaded, and `go version` shows Go 1.22 or newer, build from source
   instead with `sh "${CLAUDE_PLUGIN_ROOT}/scripts/install.sh"`. Without Go, show the user the download error and stop.
3. On Windows, tell the user to download `daleq_windows_amd64.exe` or `daleq_windows_arm64.exe` from
   https://github.com/mr-wheelkers/daleq/releases, rename it to `daleq.exe` and put it on PATH. To update an
   existing `daleq.exe`, point them to `daleq update`, or to "Updating on Windows" in docs/install.md for doing it by hand (a running `daleq.exe` cannot be
   overwritten). Then stop.
4. Run `daleq version` and `daleq doctor` (this starts the daemon) and report the result in a few lines.
5. If `~/.local/bin` is not on PATH, tell the user to add it, since the MCP server and the hook call `daleq` by name.
   They need to restart Claude Code afterwards so the MCP server starts.

Tell the user in one line that `daleq init` in a project's folder sets that project up for daleq (a
`.daleq.toml` with its tasks, a CLAUDE.md section, and the plugin enabled for everyone who opens it).

Tell the user in one line how to turn the hook off if it gets in their way: set `DALEQ_HOOK=off`, or add
`# daleq:allow` to a single command (`DALEQ_HOOK=deny` only stops it from starting dev servers as daleq jobs
itself).
