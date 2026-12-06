# Install

As a Claude Code plugin:

1. `/plugin marketplace add mr-wheelkers/daleq`
2. `/plugin install daleq@daleq`
3. `/daleq-setup`. It downloads the prebuilt `daleq` binary for your machine from the latest GitHub release, checks
   it against the release's checksums (and its build provenance when `gh` is signed in, below) and installs it to
   `~/.local/bin`. Then restart Claude Code so the MCP server starts.

The plugin brings the MCP server (`daleq mcp`), the hooks (`daleq hook pretooluse`, and `daleq hook stop` for the
verify gate, which does nothing until a project asks for it), the `daleq` skill that tells the
agent when and how to use it, a monitor that reports job events (`daleq watch`), and `/daleq-status`.

Without the plugin, install the binary yourself and add the MCP server: `claude mcp add daleq -- daleq mcp`.

Other agents (Codex CLI, Cursor, GitHub Copilot, Gemini CLI) use the same MCP server and CLI:
[agents.md](agents.md) has the setup for each, none of it tested yet.

## Setting up a project

`daleq init`, in a project's folder, prepares it so that everyone who opens it in Claude
Code uses daleq:

- `.daleq.toml`, when there is none: its build and test commands as tasks (Makefile targets first, then `go.mod`,
  `package.json` scripts with the package manager its lockfile names, `Cargo.toml`, pytest), and `[requires] go`
  from `go.mod`. An existing one is never rewritten.
- `CLAUDE.md` (or `.claude/CLAUDE.md`): a short daleq section between `<!-- daleq:begin -->` and
  `<!-- daleq:end -->`. A rerun replaces only that section; the rest of the file stays as it is.
- `.gitignore`: `.daleq.local.toml`, this machine's own settings.
- `.claude/settings.json`: the daleq plugin enabled for the project, with its marketplace, as
  `claude plugin install daleq@daleq --scope project` records it. Claude Code then asks each person who trusts the
  folder to install it; the plugin brings the hooks, the skill, the MCP server and the job events monitor. With
  `--no-plugin`, init writes those into the project instead: the hooks in `.claude/settings.json` (PreToolUse for
  Bash, PowerShell and the file tools; Stop for the verify gate), the skill in `.claude/skills/daleq/`, and
  `.mcp.json`. The monitor comes only with the plugin. It adds no hook when your user or project settings already
  run `daleq hook` (a hook an older `daleq init --no-plugin` wrote is brought up to date), and says when the plugin
  and a hand-written hook would both run.

Other keys in those JSON files keep their values and order. Running init again changes nothing. `--dry-run` shows
what it would change, `--json` prints the same as `{root, dry_run, changes: [{path, action, what, reason}], tasks,
notes}` with `action` one of `created`, `updated`, `unchanged`, `skipped`; `--no-claude-md` and `--no-toml` leave
those out.

## Installing the binary yourself

- Prebuilt: `scripts/install-release.sh [TAG]` (macOS and Linux; `PREFIX=…` to change where it goes). On Windows,
  download `daleq_windows_amd64.exe` or `daleq_windows_arm64.exe` from the
  [releases](https://github.com/mr-wheelkers/daleq/releases), rename it to `daleq.exe` and put it on PATH.
- From source (Go 1.22+): `scripts/install.sh`. Re-run either one to update; both stop the daemon (`daleq stop`) so
  that the next call starts one on the new binary, and running jobs are unaffected.

What `scripts/install-release.sh` checks before it installs:

- **Integrity**, always: the binary must match its line in the release's `SHA256SUMS`. That file comes from the same
  release, so this catches a damaged download, not a tampered release.
- **Provenance**, when `gh` is installed and signed in: `gh attestation verify` checks GitHub's build provenance
  attestation for that exact binary, which must have been signed for `mr-wheelkers/daleq` by its `build.yml`
  workflow (whatever `DALEQ_REPO` points the download at). A binary without one is refused, except from releases
  made before daleq published attestations (v0.1.0), or with `DALEQ_ALLOW_UNATTESTED=1`. Without `gh` only the
  checksum is checked, and the script says so. This shows the binary was built by daleq's CI from the repository;
  it does not vouch for the code itself.

On Windows, check a download the same way: `gh attestation verify daleq_windows_amd64.exe --repo mr-wheelkers/daleq`.

## Updating

`daleq update` installs the newest release on this machine (`daleq update v1.2.3` for a certain one):

```bash
daleq update --dry-run    # only says what it would do: daleq 1.0.0 -> 1.1.0
daleq update              # asks, then downloads, checks and installs
```

It downloads the binary for this machine from the release, makes the checks `scripts/install-release.sh` makes
(the checksum in `SHA256SUMS` always, the build provenance when `gh` is signed in), runs the new binary once to see
that it starts and is that version, and only then puts it in the place of the one that runs. The daemon is restarted
on it; running jobs keep going under their supervisors. Restart Claude Code afterwards, so that its MCP server runs
the new binary too.

- **Nothing updates by itself.** daleq never looks for releases. An update happens when you run this command, and
  it asks before it changes anything. Without a terminal there is nobody to ask, so it refuses unless you pass
  `--yes`: an agent has to show you that flag in a command you allow.
- **It replaces the file it runs from.** If daleq cannot write there (a system folder, a package manager's
  folder), it says so and changes nothing: update it the way it was installed.
- **On Windows** the running `daleq.exe` cannot be overwritten, so it is renamed to `daleq.old-TIME.exe` beside the
  new one. The next update deletes it, once no job from before runs it.
- A cluster is updated from its coordinator with `daleq cluster update` ([cluster.md](cluster.md)).

## Updating on Windows

`daleq update` does this for you. By hand: a running `daleq.exe` cannot be overwritten, and the daemon, Claude Code's MCP server
(`daleq mcp`) and each running job's supervisor all run it. Windows does let you rename it, so:

1. Rename the old one: `ren daleq.exe daleq.old.exe` in its folder.
2. Put the new download there as `daleq.exe`.
3. `daleq stop`, so that the next call starts the daemon on the new binary (running jobs keep going on the old one).
4. Restart Claude Code, so that its MCP server runs the new binary.
5. Delete `daleq.old.exe` once no job from before the update is running (`daleq list`).

Without renaming: stop the daemon (`daleq stop`), quit Claude Code, wait for running jobs to finish, replace
`daleq.exe`, and start Claude Code again.

## Checking the install

`daleq version` prints the version and the build (the git revision, with `-dirty` for uncommitted changes).
`daleq doctor` checks the install: binary on PATH and the same file as the one running, daemon running and the same
build, Claude Code hook and MCP server registered (in `$CLAUDE_CONFIG_DIR`, or `~/.claude`), jobs and pools.

## Uninstall

1. `/plugin uninstall daleq@daleq` (or `claude mcp remove daleq` without the plugin).
2. `daleq service uninstall`, if you installed the always-on service.
3. Delete `~/.local/bin/daleq` and [daleq's home](use.md#home).
