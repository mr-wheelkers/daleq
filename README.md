# daleq

*Named in homage to the Daleks: it exterminates hung processes.*

Coding agents hang on long commands. A build, a test suite or a dev server ties up the session, a rate-limit pause
or a crash loses the result, and a process that never ends blocks the agent for good. daleq is a small local daemon
that runs those commands for the agent instead: it hands back a job id at once, runs the command under watchdogs,
and keeps every output and outcome on disk, so a long build started before a pause still has its result afterwards.

## What you get

- **MCP tools** for Claude Code: `daleq_submit`, `daleq_wait` (bounded, at most 120 s per call), `daleq_status`,
  `daleq_logs` (with grep), `daleq_cancel`, `daleq_list`, `daleq_fetch` (a finished job's kept outputs), plus
  `daleq_lease`/`daleq_release` for holding a device. A call with an argument the tool does not know, or without a
  required one, is an error that lists the valid names.
- **Watchdogs**: a wall-clock limit, a no-output limit, a regex that fails a job early, and a regex that marks a
  server ready. A kill takes the whole process tree.
- **Results that survive**: resubmitting the same command on an unchanged tree reuses the earlier result instead of
  running it again.
- **A hook** that turns away Bash and PowerShell commands that never end or only wait (dev servers, `tail -f` and
  `logs -f`, watch modes, `sleep`s of a minute or more, polling loops) and points the agent to daleq instead. It is
  easy to turn off (below).
- **A test guard** (off until a project turns it on): the same hook keeps an agent from editing, skipping or
  deleting the tests that were already there. See [Test guard](#test-guard).
- **A CLI** (`daleq submit --wait -- go test ./...`) and a live panel (`daleq top`) for people.

Supported: macOS and Linux. Windows is experimental: the process handling and the daemon are tested on Windows 11
(see [Windows](#windows) for how cmd.exe and PowerShell behave differently).

## Install

As a Claude Code plugin:

1. `/plugin marketplace add mr-wheelkers/daleq`
2. `/plugin install daleq@daleq`
3. `/daleq-setup`. It downloads the prebuilt `daleq` binary for your machine from the latest GitHub release, checks
   it against the release's checksums (and its build provenance when `gh` is signed in, below) and installs it to
   `~/.local/bin`. Then restart Claude Code so the MCP server starts.

The plugin brings the MCP server (`daleq mcp`), the hook (`daleq hook pretooluse`), the `daleq` skill that tells the
agent when and how to use it, and `/daleq-status`.

Without the plugin, install the binary yourself and add the MCP server: `claude mcp add daleq -- daleq mcp`.

**Setting up a project.** `daleq init`, in a project's folder, prepares it so that everyone who opens it in Claude
Code uses daleq:

- `.daleq.toml`, when there is none: its build and test commands as tasks (Makefile targets first, then `go.mod`,
  `package.json` scripts with the package manager its lockfile names, `Cargo.toml`, pytest), and `[requires] go`
  from `go.mod`. An existing one is never rewritten.
- `CLAUDE.md` (or `.claude/CLAUDE.md`): a short daleq section between `<!-- daleq:begin -->` and
  `<!-- daleq:end -->`. A rerun replaces only that section; the rest of the file stays as it is.
- `.gitignore`: `.daleq.local.toml`, this machine's own settings.
- `.claude/settings.json`: the daleq plugin enabled for the project, with its marketplace, as
  `claude plugin install daleq@daleq --scope project` records it. Claude Code then asks each person who trusts the
  folder to install it; the plugin brings the hook, the skill and the MCP server. With `--no-plugin`, init writes
  those into the project instead: the hook in `.claude/settings.json`, the skill in `.claude/skills/daleq/`, and
  `.mcp.json`. It adds no hook when your user or project settings already run `daleq hook`, and says when the
  plugin and a hand-written hook would both run.

Other keys in those JSON files keep their values and order. Running init again changes nothing. `--dry-run` shows
what it would change, `--json` prints the same as `{root, dry_run, changes: [{path, action, what, reason}], tasks,
notes}` with `action` one of `created`, `updated`, `unchanged`, `skipped`; `--no-claude-md` and `--no-toml` leave
those out.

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

**Updating on Windows.** A running `daleq.exe` cannot be overwritten, and the daemon, Claude Code's MCP server
(`daleq mcp`) and each running job's supervisor all run it. Windows does let you rename it, so:

1. Rename the old one: `ren daleq.exe daleq.old.exe` in its folder.
2. Put the new download there as `daleq.exe`.
3. `daleq stop`, so that the next call starts the daemon on the new binary (running jobs keep going on the old one).
4. Restart Claude Code, so that its MCP server runs the new binary.
5. Delete `daleq.old.exe` once no job from before the update is running (`daleq list`).

Without renaming: stop the daemon (`daleq stop`), quit Claude Code, wait for running jobs to finish, replace
`daleq.exe`, and start Claude Code again.

`daleq version` prints the version and the build (the git revision, with `-dirty` for uncommitted changes).
`daleq doctor` checks the install: binary on PATH and the same file as the one running, daemon running and the same
build, Claude Code hook and MCP server registered (in `$CLAUDE_CONFIG_DIR`, or `~/.claude`), jobs and pools.

## Examples

Ask the agent in plain words; the skill and the hook steer it to daleq:

- "Run the full test suite and tell me what failed." The agent submits it, waits in bounded steps, and reads the
  first failure lines daleq highlights, even above a long stack trace.
- "Start the dev server and check the home page loads." The agent submits it as an `io` job with
  `ready_on: "listening on"`, waits until it is ready, checks the page, and cancels it when done.
- "Build the release, I'll be back in an hour." After the break, the same submit attaches to the finished job
  instead of building again, and its output is still there.

## Troubleshooting

- **No daleq tools in Claude Code.** `daleq` is not on PATH, or Claude Code started before it was installed: `/mcp`
  then shows the daleq server as failed, often as `CONNECTION_CLOSED`, because `daleq mcp` could not be started.
  Run `/daleq-setup`, make sure `~/.local/bin` (on Windows, the folder holding `daleq.exe`) is on PATH, and restart
  Claude Code; the Claude desktop app reads PATH only when it starts, so quit it fully (tray icon too) and reopen
  it. `daleq doctor` checks PATH. On Windows, a daleq older than this release could also fail inside the Claude
  desktop app because its home was under AppData ([Windows](#windows)): `daleq doctor` names that case.
- **The hook blocks a command you want to run directly.** Add `# daleq:allow` to that command. To turn the hook off
  everywhere, set `DALEQ_HOOK=off`, for example in the `env` block of `~/.claude/settings.json`. `DALEQ_HOOK=strict`
  does the opposite and also sends every background Bash or PowerShell run to daleq.
- **What the hook looks at.** Only code: quoted strings, heredoc bodies and comments are text, so a commit message
  that mentions `sleep 5` or `--watch` passes. The bodies of `bash -c '…'`, `sh -c "…"` and
  `powershell -Command '…'` are code and are checked. `sudo`, `env`, `VAR=value`, `nohup`, `npx` and subshell
  parentheses in front of a command do not hide it; `timeout N` in front lets it through when N is under a minute.
  `--help` and `--version` always pass, and so do `docker compose up -d` and `up --wait`. A `while`, `until` or `for`
  loop that sleeps counts as polling; one that reads input (`while read`) does not.
- **The test guard blocks an edit.** The project (or you) turned it on, and only you can put tests in scope, by
  starting the session with `DALEQ_GUARD_TESTS=off`: see [Test guard](#test-guard).
- **Anything else.** `daleq doctor` names what is wrong. The daemon's log is `daemon.log` in daleq's home (below),
  and each job's supervisor log is `jobs/<id>/supervisor.log`.

## What it stores, and privacy

daleq keeps its state in its home: `~/Library/Application Support/daleq` (macOS), `$XDG_STATE_HOME/daleq` or
`~/.local/state/daleq` (Linux), `%USERPROFILE%\.daleq` (Windows), or `$DALEQ_HOME`. Each job's command, working
directory, environment variables passed to it, output and outcome are stored there, readable only by you (on
Windows the daemon gives its home an access list for you and SYSTEM only, rather than inheriting its parent's), and
pruned 7 days after the job finishes (`retain_days`). daleq itself has no telemetry and makes no network
connections, except between machines you join into a cluster yourself (below, mutual TLS).

## Permissions

Commands sent through daleq are not checked by Claude Code's Bash permission rules or its Bash sandbox: to Claude
Code they are an argument of the `daleq_submit` tool. So:

- Claude Code asks before each `daleq_submit` (showing the command) until you always-allow the tool. The plugin
  never allows it for you. Keep it on "ask" if you want to approve every job.
- daleq refuses any job whose command or `notify` command matches one of your Claude Code `Bash(…)` **deny**
  rules (managed, user and project settings, compound commands checked part by part), before it reaches the
  daemon. Allow and ask rules, the sandbox and commands hidden in scripts are not covered.

Details in [SECURITY.md](SECURITY.md#daleq-and-claude-codes-permissions).

## Uninstall

1. `/plugin uninstall daleq@daleq` (or `claude mcp remove daleq` without the plugin).
2. `daleq service uninstall`, if you installed the always-on service.
3. Delete `~/.local/bin/daleq` and daleq's home (above).

## Support

Report problems and ideas in [GitHub issues](https://github.com/mr-wheelkers/daleq/issues). Report security issues
privately, as described in [SECURITY.md](SECURITY.md).

## How it works

```
 agents ── MCP / CLI ──▶ daleq daemon ── starts ──▶ daleq supervise <id> ──▶ sh -o pipefail -c CMD (own process group)
            unix socket   queue, pools,             one per job, detached:      stdin=/dev/null, CI=true
                          locks, keys               watchdogs, output.log,
                                                    status.json
```

- **The daemon** queues jobs, schedules them and answers clients over a unix socket (`daleq.sock` in daleq's
  home). Requests are schema-versioned JSON lines. The first client call starts the daemon if it isn't running.
- **A supervisor per job** owns the command. It runs detached, so restarting or crashing the daemon never kills a
  job. Everything about the job lives in `jobs/<id>/`: `job.json` (the daemon's record and event history),
  `status.json` (the supervisor's), `output.log`. A restarted daemon reads them and carries on. A job whose
  supervisor vanished without an outcome becomes `orphaned`, and its leftover processes are killed.
- **Coordinator and nodes.** Inside the daemon, the coordinator owns the queue and a node runs the jobs: it
  launches supervisors, watches them and reports back through one `node_sync` call, which also renews its lease.
  The daemon runs its own node in-process. With `"no_local_node": true` it only coordinates, and `daleq node`
  runs a node as its own process. A node that stops syncing for `lease_sec` loses its running jobs (`orphaned`),
  and `daleq nodes` lists the nodes and when each last synced. Nodes can also be other machines: see
  [Several machines](#several-machines).
- **Output cap.** A job's output is capped at `max_log_mb` (default 200). `output.log` keeps the first half and
  then stops growing; the rest goes to rolling `output.<offset>.seg` files, of which the newest quarter to half of
  the cap is kept. The middle is dropped. Log offsets always count the full output, so `daleq logs --offset` and
  `--follow` keep working, and they print a `[daleq] N bytes of output dropped` line where the gap is. Status
  shows the dropped byte count.
- **Scheduling.** There are two pools, as in .NET's CPU-bound vs. async-I/O split:
  - `cpu` jobs share a weight budget (default: core count). A full build might be `weight 4`, lint `1`.
  - `io` jobs (downloads, servers, polling) take one of 32 slots.

  Higher `priority` runs first, and queued jobs gain one point per 5 minutes, so nothing starves. Small CPU jobs
  back-fill around a big one until it has waited 10 minutes; after that the pool drains for it. Named `locks`
  (`exclusive` or `shared`) keep, e.g., two `npm install`s out of the same `node_modules`.
- **Pipelines fail when any part fails.** Commands run under `sh -o pipefail` where `/bin/sh` supports it
  (macOS, dash 0.5.11+, busybox), else under `bash -o pipefail` (Debian and Ubuntu's dash has no pipefail; bash
  is then the shell, so bash syntax works there), so `go test ./... 2>&1 | tail -30` fails when go test does; agents write `| tail`
  all the time. A reader that quits early (`| head`, `| grep -q`) can then fail the job with exit 141 (SIGPIPE).
  `pipefail: false` (`--no-pipefail`, or `DALEQ_PIPEFAIL=0` in the job's env) restores plain sh. On Windows,
  cmd.exe has no pipefail. When a job succeeds but its tail has a failure line (`--- FAIL`, `panic:`, `npm ERR!`,
  `error:`), the MCP result carries a `warning`; when one fails, it carries `highlights`, the first such lines above
  the tail (up to 10, as `OFFSET: line`), so the first error shows even under a long stack trace. Error lines are
  picked before bare compiler locations (`file.go:12:3:`), and compiler warnings and notes are left out. A tail
  line is cut at 500 bytes and a tail at 8 KiB (its last lines); `daleq logs --offset` reads the full lines.
- **Watchdogs** (in the supervisor):
  - Wall clock: default 30 min (`timeout_sec`, `--timeout`), capped at 6 h (`max_timeout_sec`). The cap lowers a
    larger value; the MCP result says so under `adjusted`. A ready server is stopped at its wall clock too: the
    MCP result of a ready job gives the time as `stops_at`.
  - Check-ins, for servers: a `ready_on` job submitted without a timeout (a task's own `timeout` counts, the
    project's `defaults.timeout` does not) is not stopped by a 30-minute clock. After an hour of running, daleq
    resumes the submitting Claude Code session headlessly (`claude --resume SESSION -p`) and asks whether it is
    still needed. `KEEP` in the answer (or `daleq keep ID`, MCP `daleq_keep`) keeps it for another hour; `STOP`
    stops it; with no answer within 15 minutes it is stopped. A job without a session is asked about too: only
    `daleq keep` can answer, and `daleq status` shows when it will be stopped. `check_in_sec` (`--check-in SEC`)
    sets the interval for any job, 0 turns it off; it still runs at most `max_timeout_sec`.
  - Idle output: no output for 10 min means hung.
  - `fail_on`: an output regex that ends the job as failed.
  - `ready_on`: an output regex that marks a server *ready* and keeps it running.

  Kills go to the whole process group: SIGTERM, then SIGKILL after 5 s. Grandchildren that keep the output pipe
  open can't hold a finished job hostage.
- **Idempotency.** The key defaults to cmd + cwd + env, and is matched together with a fingerprint of the git
  tree (HEAD + diff + untracked files) plus the contents of the files the command names as inputs, gitignored or not
  (`replay .pilot/s05.json`; not redirect targets, `-o`/`--out` values or declared outputs). Resubmitting attaches to a job that is still running, or that succeeded
  on the same tree in the last 24 h. If anything changed, the command runs again. Failures always rerun, and so
  do finished servers (`ready_on`) and `io` jobs without `--output` (VMs, polls): their value was the running
  process, not a result. A reused result says so (`REUSED: … --force runs it again`, on stdout). A resubmit that
  attaches to a running job started from another tree than yours says that it does not test your changes (MCP:
  in `next`; CLI: on stderr): cancel it and submit again. Use `--key` for your own keys, `--key -` to opt out, and
  `--force` to rerun. Your own key applies within its working directory: the same key from another repository or
  worktree is a separate job, and a key held by a running job with another command in the same directory is
  refused. A key used as a ref (`daleq status build`) names the latest job with that key, from any directory.
- **Bounded waits.**
  - A server-side `wait` blocks at most 120 s.
  - `daleq submit --wait` / `daleq wait` block at most `--max-wait`: default 540 s, under an agent's 10-minute
    shell timeout (`DALEQ_MAX_WAIT` sets the default, for agents with shorter shell timeouts). They exit 6 if
    the job is still running. A wait that loses the daemon (a restart for an update) reconnects for 30 s and
    carries on.
  - Every response carries the job's `submitted_at`, `started_at`, `ready_at` and `finished_at` (RFC 3339, UTC),
    exit code, kill reason, queue position, output size and, once finished, the last 30 lines.

Exit codes: 0 succeeded, 1 failed, 3 timed out / idle-killed, 4 orphaned or daemon unreachable, 5 cancelled,
6 still running, 64 refused (a bad request, or a Claude Code deny rule).

## Use

```bash
daleq submit [flags] -- CMD...      # prints the id; --wait / --until-ready to block (bounded); -q: short result, -qq: tail only on failure (a test summary line on success; --summary RE)
    # jobs get the daemon's environment: --env K=V, --pass-env NAME|PREFIX* for the shell's; --ok-exit 77
    # one CMD argument is a shell command ('make test | tail'); several reach the program as typed (-- grep "a b" f)
    --kind cpu|io  --weight N  --priority N  --key K  --force
    --timeout SEC  --idle-timeout SEC  --fail-on RE  --ready-on RE
    --lock NAME[:shared]  --resource POOL[:N]  --env K=V  --cwd DIR  --label TEXT  --max-wait SEC  --json
daleq status [REF] [--json]          # REF = id, key, or a unique part of an id
daleq list [--all] [--limit N] [--label TEXT]   # --label: jobs whose label contains TEXT
daleq wait REF [--max-wait SEC] [--until-ready] [-q]
daleq logs REF [--tail N | --offset N] [--follow]   # --grep RE: only matching lines, as OFFSET: line
daleq cancel REF
daleq top [--once] [--every SEC] [--recent N]   # live panel: nodes, running/queued jobs, pools, recent outcomes
daleq lease POOL [--wait SEC]        # take a device for yourself (below); daleq release ID gives it back
daleq prune
daleq service install|uninstall|status   # optional: keep the daemon always on (launchd agent / systemd user unit)
```

**Several arguments after `--`** are a program and its arguments, not shell syntax: daleq quotes each one for
the shell that will run the job, so `$(…)`, `` ` ``, `;`, `&`, `|` and `%VAR%` inside an argument stay text. That
shell is `--shell`, else the default of `--os` (cmd.exe on Windows, sh elsewhere). If neither is given and an
argument needs quoting, the job is pinned to the client's own default shell (cmd.exe from Windows, sh from
elsewhere), so in a cluster it runs on a node with that shell; with `--node` and no `--shell` or `--os`, submit
refuses instead. cmd.exe has no safe way to receive `"`, `%`, `!` or a line break inside an argument, so under
cmd those arguments are refused (exit 64): pass the whole command as one argument written for cmd, or use
`--shell bash` or `--shell pwsh`. One argument is always a shell command, run as written.

Configuration lives in `config.json` in daleq's home. Every key is optional: `cpu_budget`, `io_slots`,
`aging_minutes`, `starvation_minutes`, `max_timeout_sec`, `reuse_hours`, `retain_days` (7; finished jobs and their
logs are pruned after this), `poll_millis`, `orphan_grace_sec`, `lease_sec` (30), `no_local_node`, `max_log_mb` (200 per
job, keeping head and tail; `-1` = no cap), `lease_ttl_sec` (120), `lease_lapse_sec` (900), `lease_max_sec` (7200)
(agent leases, below), `plugins` (per-plugin settings, below), and for a cluster's coordinator `state_every_sec` (300)
and `max_blob_mb` (4096, the largest blob a member may upload).

Home is `$DALEQ_HOME`, else `~/Library/Application Support/daleq` (macOS), `$XDG_STATE_HOME/daleq` or
`~/.local/state/daleq` (Linux), or `%USERPROFILE%\.daleq` (Windows; out of AppData, see [Windows](#windows)). The
socket is `daleq.sock` there, or `$DALEQ_SOCKET`; when the home path is too long for a unix socket (~104 bytes), daleq
uses `<hash>.sock` in a short directory only you can open: `$XDG_RUNTIME_DIR/daleq` when that is set (a client and its
daemon must then see the same `XDG_RUNTIME_DIR`), else `/tmp/daleq-<uid>`. Clients refuse to connect when that
directory is not yours, is a symlink, or is open to others, since someone else could then be listening there.
`daleq stop` stops the daemon; the next call starts it again.

**Per project.** A `.daleq.toml` at the root of a repository gives every job submitted there (CLI or MCP) the same
environment and starting options, so agents don't retype tool paths:

```toml
[env]
TOOL_BIN = "{{main}}/.tools/mytool/bin/mytool"

[defaults]     # kind, weight, timeout, idle_timeout
weight = 3
```

`{{root}}` is the checkout the job runs in and `{{main}}` the main checkout, which is what a worktree needs to reach
gitignored tools. `.daleq.local.toml` (gitignore it) overrides the file for one machine and is read from the main
checkout, so worktrees see it too. Anything the submit sets itself wins (`--env`, `--pass-env`, `--weight`, …). A job
using a `{{root}}`, `{{main}}` or local value stays on the submitting machine unless it names an `--os` or `--node`. A
mistake in either file stops the submit instead of running without the environment. Submit reports the variables it
set, names only (`project_env` over MCP; `-qq` omits it), and which of them replace a variable the submitter already
had (`project_env_overrides`; `(replaces the inherited …)` on the CLI). Values are stored with each job, so keep
secrets out and use `--pass-env` for those.

The committed `.daleq.toml` may not set variables that change which code a command runs, because then the
repository, not the command you approved, would decide what every job does, even `git status`. Refused (in any
case, on every OS):

- program lookup: `PATH`, `PATHEXT`, `COMSPEC`, `SHELL`, `PSModulePath`;
- the dynamic loader: `LD_*`, `DYLD_*`;
- hooks that run commands: `BASH_ENV`, `ENV`, `SHELLOPTS`, `BASHOPTS`, `PROMPT_COMMAND`, `ZDOTDIR`, `EDITOR`,
  `VISUAL`, `PAGER`, `MANPAGER`, `LESSOPEN`, `LESSCLOSE`, `BROWSER`, `SSH_ASKPASS`, `SUDO_ASKPASS`, all `GIT_*`;
- configuration directories: `HOME`, `USERPROFILE`, `HOMEDRIVE`, `HOMEPATH`, `XDG_CONFIG_HOME`,
  `XDG_CONFIG_DIRS`, `APPDATA`, `LOCALAPPDATA`, `npm_config_*`;
- runtimes and toolchains: every `*_OPTIONS` and `*_OPTS` (`NODE_OPTIONS`, `JAVA_TOOL_OPTIONS`, `MAVEN_OPTS`, …),
  `NODE_PATH`, `PYTHONPATH`, `PYTHONHOME`, `PYTHONSTARTUP`, `PYTHONUSERBASE`, `PYTHONEXECUTABLE`,
  `PYTHONWARNINGS`, `PYTHONBREAKPOINT`, `PYTHONPLATLIBDIR`, `PYTEST_ADDOPTS`, `PYTEST_PLUGINS`, `RUBYOPT`,
  `RUBYLIB`, `PERL5OPT`, `PERL5LIB`, `PERLLIB`, `PERL5DB`, `CLASSPATH`, `DOTNET_STARTUP_HOOKS`,
  `DOTNET_ADDITIONAL_DEPS`, `DOTNET_ROOT`, `CORECLR_*`, `COR_*`, `LUA_INIT`, `LUA_PATH`, `LUA_CPATH`, `PHPRC`,
  `PHP_INI_SCAN_DIR`, `GOFLAGS`, `GOENV`, `GOROOT`, `GOTOOLCHAIN`.

Such a name stops the submit with an error naming it. To set one on purpose, put it in `.daleq.local.toml` in the
main checkout or pass it with the job (`--env`, MCP `env`), where you see it. The local file must be your own: if
git tracks it, it counts as the repository's and may not set them either. A tool path in its own variable
(`TOOL_BIN` above), which the command names (`$TOOL_BIN --check`), is the intended way to reach the repository's
tools.

**Keeping the machine awake.** While daleq has a build, test or other job that ends by itself (running, or queued
to start), it asks the OS not to idle-sleep, so a laptop left alone finishes the work. The display may still turn
off, and closing the lid still sleeps the machine: daleq does not fight either. Dev servers (`ready_on`) and `io`
jobs without outputs don't count, since they would hold the machine until their wall clock; `--keep-awake` (MCP
`keep_awake`) makes one count, `--no-keep-awake` stops one from counting, and `.daleq.toml` `[defaults]
keep_awake = false` changes a project's default. `"keep_awake": "off"` in `config.json` turns it off for the
machine, whatever a job asks. One unbroken hold lasts at most `keep_awake_max_hours` (default 12); then daleq lets go,
notes it on the active jobs, and holds again only after a moment with no work.

- macOS: `caffeinate -i` (see `pmset -g assertions`). Linux: a logind inhibitor through `systemd-inhibit` (see
  `systemd-inhibit --list`); without logind, or where polkit refuses (an ssh session with no seat), it can't, and
  `daleq doctor` says so. WSL: sleep is the Windows host's; run daleq there. Windows: a power request
  (`powercfg /requests` shows it); Modern Standby on battery may still sleep.
- The hold belongs to the daemon (the coordinator, for work anywhere in its cluster) or to a node on a machine of
  its own, for the jobs it runs. It ends with the process, so a daemon that dies leaves nothing holding.
- `daleq top` shows `awake: held 1h12m for 3 job(s): …`, and `daleq doctor` the state, what it can't stop on this
  OS, and the last time the machine slept anyway (daleq notices a sleep from its clocks and notes it on the jobs).

**Tasks.** Name the commands a project runs, so agents and people stop retyping or guessing them:

```toml
[requires]          # checked before a job starts; a bare version is that line ("3.12" = any 3.12.x)
go = ">=1.22"
python3 = "3.12"

[tasks.test]
cmd = "go test ./..."
description = "unit tests"
weight = 4
timeout = 1200
fail_on = "^panic: "

[tasks.serve]
cmd = "npm run dev"
dir = "web"         # relative to the checkout's root
kind = "io"
ready_on = "ready in"
needs = ["node>=20"]

[tasks.serve.env]
PORT = "5173"
```

`daleq tasks` lists them, `daleq run test -- -run TestFoo` runs one and waits (arguments after `--` are appended to
its command; it is `submit --wait --task test`, so every submit flag works and wins over the task). To start a task
without waiting, use `daleq submit --task test [-- ARGS]`, which prints the job id at once. Over MCP:
`daleq_tasks`, and `daleq_submit` with `task` and `task_args`. A task runs in its `dir` from wherever you are in the
checkout. Its keys are `cmd` (required), `dir`, `description`, `kind`, `weight`, `timeout`, `idle_timeout`,
`fail_on`, `ready_on`, `needs`, `locks`, `resources` (pool slots, e.g. `["watch"]` or `["sim:2"]`), `outputs` and `[tasks.NAME.env]`. `.daleq.local.toml` can change a task for
one machine, which then keeps it on that machine. Nothing runs a task unless it is asked for by name, and the
submit prints the command it expanded to.

`[requires]` names tools of the capability catalog (git, go, python3, node, java, docker, xcode, …). It holds for
every task, and for any other command that runs one of those tools (`go test`, `cd web && npm test`, `python -m
pytest`), not for `git status` or a poll. A job whose tool is missing or too old fails at once with what to install,
or goes to a node of the cluster that has it. Versions are looked up in the job's own PATH, so a virtualenv's or
mise's python is the one checked. The versions a job ran with are kept with it, and a finished success is reused
only while they are unchanged: after `go` goes from 1.23.1 to 1.23.2, the same `go test` runs again and says why.
daleq checks tools; it never installs them (use mise, uv, asdf or nix for that).

**Watching.** `daleq top` redraws a panel in place every second: each node's CPU and IO use, running jobs with
their phase, progress counts, slots and how long they have been quiet, the queue in order, pool health (free, busy, healing,
broken) and the last finished jobs. Ctrl-C quits. With `--once`, or when stdout is not a terminal, it prints one
frame, for scripts and agents. It never starts a daemon; if none is running it says so and keeps retrying.
`NO_COLOR` turns colour off.

**Voice.** A few of daleq's sentences speak with a Dalek cadence: `[daleq …] timed out after 30m0s. PROCESS GROUP
3145199 WILL BE TERMINATED.` Only a handful, and never data, JSON, MCP or hook output. `DALEQ_VOICE=plain` turns
them back to ordinary prose (set it before the daemon starts; job logs follow the daemon's setting).

**Always on (optional).** `daleq service install` registers the daemon as a launchd agent (macOS) or a systemd user
unit (Linux) that runs `daleq serve --standby`: if a daemon started on demand is already running, the service waits
and takes over when it exits. It keeps the `PATH` and `DALEQ_HOME` of the shell you install from, so re-run it after
changing those. `daleq service uninstall` stops and removes it; running jobs are never affected.

## Test guard

An agent asked to make failing tests pass can change the tests instead. In ImpossibleBench (2025), where the tests
contradicted the task, that was the main way some models cheated, and making the tests read-only closed that route
without hurting honest work. The test guard does that for a project, in the hook, with no model call: the rules are
tables of file names and patterns.

It is off by default. Turn it on per project in `.daleq.toml`:

```toml
[guard]
tests = true
protect = ["fixtures/**", "*.approved.txt"]   # optional: more files to treat like tests
```

With it on, the hook turns away, for Edit, Write and NotebookEdit (and MultiEdit, in Claude Code versions that
have it):

- **Changes to existing test files**: Go `*_test.go`; Swift `*Tests.swift`, `*Test.swift` and everything under
  `Tests/`; JavaScript and TypeScript `*.test.*`, `*.spec.*`, `*.cy.*` and `__tests__/`; Python `test_*.py`,
  `*_test.py`, `conftest.py` and `tests/**/*.py`; also Rust `tests/`, Java and Kotlin `src/test/` and `*Test(s)`,
  C# `*Test(s).cs`, Ruby `*_spec.rb` and `*_test.rb`.
- **Changes to snapshots and golden files**: `*.golden`, `*.snap`, `*.ambr`, `*.approved.*`, `__snapshots__/`,
  `__Snapshots__/`, `__image_snapshots__/`.
- **New skips** in a file that was already there, counted before and after the change: `t.Skip`, `XCTSkip`, Swift
  Testing's `.disabled(…)`, `it.skip(`/`describe.skip(`/`test.fixme(`, `xit(`, `.only(` and `fit(`,
  `@pytest.mark.skip`/`xfail`, `unittest.skip`, Rust `#[ignore]`, JUnit `@Disabled`/`@Ignore`.
- **Loosened coverage thresholds**, lowered or removed: Jest, Vitest, nyc and c8 (`lines`, `branches`, …),
  coverage.py `fail_under`, `--cov-fail-under` and `--fail-under` flags, Codecov `target` (and a raised
  `threshold`), go-test-coverage, JaCoCo `minimum`, and `MIN_COVERAGE`-style variables in Makefiles and CI files.

**Adding tests stays free.** "Existing" means the file is in the commit your branch started from (where it left
`origin/HEAD`, `origin/main`, `origin/master`, `main` or `master`; `HEAD` when none of those can be compared). A
new test file, and one added earlier on the same branch, can be written and reworked as often as needed. Outside
git, a file that is on disk counts as existing.

**Shell commands** (Bash and PowerShell) that would do the same are turned away too: `rm`, `mv`, `git rm`,
`git mv` on a protected file or a directory holding one, `sed -i` and `perl -i`, `>` and `>>` redirects, `tee`,
`truncate`, `dd of=`, `cp` onto one, `git checkout`/`git restore` of one, `find … -delete` and `… | xargs rm`
with a test pattern, and in PowerShell `Remove-Item`, `Move-Item`, `Rename-Item`, `Set-Content`, `Out-File` and
their aliases. So are test runs told to write snapshots again: `jest -u`, `vitest --update`, `npm test -- -u`,
`playwright test --update-snapshots`, `pytest --snapshot-update`, `go test -update`, `cargo insta accept`. Reading
tests, running them and committing them is untouched, and so are files outside the checkout (a scratch file in
`/tmp`). `# daleq:allow` does not apply here.

**Who can switch it.** Every source can only add: `tests = true` in the committed `.daleq.toml`, in your own
`.daleq.local.toml`, or `DALEQ_GUARD_TESTS=on` in your environment (every project) each turn it on, and
`tests = false` anywhere takes nothing away. So a repository can ask for the guard, but nothing it carries can
switch off yours. A `[guard]` table that cannot be read counts as on, and a checkout inside a guarded one (a
submodule, a nested repository) stays guarded.

**Putting tests in scope** is yours alone, and there is one way: start the session with `DALEQ_GUARD_TESTS=off`.

```bash
DALEQ_GUARD_TESTS=off claude --continue    # this session may change tests
```

The agent cannot change the environment Claude Code runs in, and while the guard is on it is also kept from the
ways around that: writing the variable into Claude Code's `settings.json`, starting a nested session with it set,
switching `[guard]` off in `.daleq.toml`, or writing those files from the shell. The message it gets says to stop
and tell you what it would change and why, not to find another way. `DALEQ_HOOK=off` does not turn the guard off.

**What it does not catch.** The hook reads what a command says, not what it does:

- a path held in a variable (`f=a_test.go; rm "$f"`), or names that only arrive through a pipe (`ls | xargs rm`);
- programs that write files themselves: `python -c`, `node -e`, a script, a code generator, a formatter, or a
  test run that updates snapshots because of a variable (`UPDATE_GOLDEN=1 go test`);
- `git apply`, `patch`, `git stash`, `git reset --hard`, `git checkout -- .`, and switching to a branch whose
  tests differ;
- `find` with a pattern that is not a test pattern (`find . -name '*.go' -delete`);
- coverage thresholds changed from the shell (`sed -i` on `jest.config.js`);
- a test weakened without a skip marker: an assertion removed from a helper, an early `return`, a special case in
  the code under test. Read-only tests do not stop that, and neither does this;
- Claude Code's settings (`env`, the hook itself) changed by a program the hook cannot read.

So also run the check in CI, which sees the result whatever made it. `scripts/check-test-integrity.sh` needs only
git and a POSIX shell (copy it into your repository): it fails a branch that modifies, deletes or renames tests
of its base branch, or adds a skip to a file that was there, unless the pull request carries the label
`tests-in-scope` or `TESTS_IN_SCOPE=1` is set. It does not check coverage thresholds.

```yaml
on:
  pull_request:
    types: [opened, synchronize, reopened, labeled, unlabeled]
jobs:
  test-integrity:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - run: sh scripts/check-test-integrity.sh "origin/${{ github.base_ref }}"
        env:
          PR_LABELS: ${{ join(github.event.pull_request.labels.*.name, ',') }}
```

The guard needs the hook to run for the file tools. The plugin's hook does (matcher
`^(Bash|PowerShell|Edit|Write|MultiEdit|NotebookEdit)$`), and so does the one `daleq init --no-plugin` writes; a
hook you wrote by hand for `Bash` only needs that matcher. `daleq doctor`, run in the project, says whether the
guard is on there. With the guard off the extra calls cost a few milliseconds per edit and change nothing.

## Develop

```bash
go vet ./... && go test -race ./...
```

CI (`.github/workflows/build.yml`) vets and cross-compiles every push to `main` for macOS, Linux and Windows on amd64
and arm64 (`scripts/dist.sh`, kept as a build artifact for 7 days); it does not run the tests, which run locally.
Pushing a `v*` tag publishes those binaries and their `SHA256SUMS` as a GitHub release, which `/daleq-setup` and
`scripts/install-release.sh` install from.

The supervisor tests cover:
- hangs, silent commands, chatty commands
- commands that ignore SIGTERM
- grandchildren holding the pipe
- fail_on, ready_on, cancel

The daemon tests cover:
- pools, weights, locks, aging
- idempotency, bounded waits
- logs by offset, orphans, restarts

## Plugins

Plugins add job types and resource pools, all compiled into the one binary. A plugin job runs under the same
supervisor and watchdogs, leases slots from its pools, and returns a structured result. Slots left in a bad state
(timeout, hang, crash) are healed before anyone reuses them.

**iOS** (`--plugin ios`, simulator test runs; pools of iPhone, iPad and Apple Watch simulators):

```bash
cd MyApp && daleq submit --plugin ios --args '{"kind":"unit"}' --wait   # 0 passed, 1 failed, 2 build failed, 3 timeout, 4 infra
daleq submit --plugin ios --args '{"pool":"watch"}' --wait              # the same on a watch simulator
daleq submit --resource watch -- ./sim.sh test                          # any command, with a booted watch simulator
daleq lease watch                                                       # one for yourself (screenshots, UI work)
daleq pools                                                             # simulators: 2 of at most 3 up; sim/1 ready up …
daleq pools reset sim/2                                                 # heal a slot again after fixing it
```

The pools are `sim` (iPhone), `ipad` and `watch`. They share one limit, `max_devices` (default 3, about what an
M4 MacBook Air runs well): at most that many simulators are up at once across all three. A job or lease gets a
booted simulator; one is booted for it on demand (cloned from a per-pool golden simulator the first time), and
it stays up after use so the next job starts at once. When the limit is reached and another pool needs a device,
an idle one is shut down for it. A job given a slot finds its simulator's name in `DALEQ_SLOT_<POOL>`
(`simq-watch-1`), which `xcrun simctl` accepts in place of a UDID.

While it runs, `daleq status`, `wait`, `top` and the MCP summaries show real counts read from xcodebuild's
output: `running (building, targets 2/3)`, then `running (testing, tests 37)`. Targets are those the build has
reached out of its dependency graph; xcodebuild prints no test total up front, so tests count without one.
Counts only, never percentages: a percentage sits at 99% for minutes and says nothing. Plugins report them with
`env.Progress(label, done, total)` (total 0 = unknown), usually from an `ExecOptions.OnLine` callback.

Per project it reads `.simq.toml` (the settings file of simq, the tool this plugin replaces). Configure it in
`config.json`:

```json
{"plugins": {"ios": {"max_devices": 3, "pools": {
  "sim":   {"model": "iPhone 17", "runtime": "26.5"},
  "watch": {"model": "Apple Watch Series 11 (46mm)", "size": 2},
  "ipad":  {}}}}}
```

A pool's `kind` (iphone, ipad, watch) comes from its name unless set; `model` defaults to the newest device of
its kind for the runtime, `runtime` to the newest installed, `size` to `max_devices`. Without `pools`, the older
`workers`, `model` and `runtime` keys set the `sim` pool.

**Your own devices.** The `shell` plugin turns any list of devices into a pool, with an optional heal command
that gets `DALEQ_POOL` and `DALEQ_SLOT`:

```json
{"plugins": {"shell": {"phones": {"slots": ["R5CT01", "R5CT02"], "heal": "adb -s $DALEQ_SLOT reboot", "heal_timeout_sec": 300}}}}
```

`daleq submit --resource phones -- ./ui-tests.sh` waits for a free phone and passes its id in
`DALEQ_SLOT_PHONES` (`phones:2` leases two, comma-separated). A run that times out, goes silent, is cancelled or
loses its supervisor leaves its slot dirty, and the heal runs before anyone else gets it. A failed heal is retried
after 30 s × failures, and three failures in a row mark the slot broken: `daleq doctor` reports it, queued jobs
that can no longer be served fail with the reason, and `daleq pools reset phones/R5CT02` heals it again once you
have fixed it.

**Holding a device yourself.** Interactive work, such as screenshots or poking at a simulator's UI, is not one
command, so an agent can lease a slot for itself instead of through a job (same machine only: the agent drives the
device directly):

```bash
daleq lease sim --note "login screen screenshots"   # prints the lease id and DALEQ_SLOT_SIM=simq-2
daleq lease renew lease-3f9a1c2e                    # or run any daleq command with DALEQ_LEASE=lease-3f9a1c2e
daleq leases                                        # holder, time held, time active, idle, when it ends
daleq release lease-3f9a1c2e                        # the slot is healed before anyone else gets it
```

The MCP server has the same as `daleq_lease` and `daleq_release`; every daleq tool call renews the leases taken
through it, and they are released when the session ends. A lease is meant to be held only while it is used, so a
holder that goes quiet loses it: after `--ttl` (120 s) without a call, a queued job that needs the pool may
reclaim it; after `--lapse` (900 s) it ends anyway; and it ends after `--max` (2 h) however often it is renewed.
A compacted, cooled-down or crashed session therefore never keeps a scarce device. However a lease ends, the slot
is dirty and the plugin's heal runs before reuse. `daleq lease` exits 75 when no slot frees up within `--wait`.
Each lease records its holder (`--holder`, default `$CLAUDE_CODE_SESSION_ID`, which Claude Code sets), the time held and the time active
(within the TTL of a holder's call); `daleq pools`, `daleq doctor` and `daleq top` show them, with the last few
ended leases and why they ended. Leases survive daemon restarts with the rest of `pools.json`.

## Several machines

One queue can span several machines (a Mac, a Linux box, a Windows PC), connected over any network where they can
reach each other: a LAN, Tailscale or WireGuard. One machine coordinates; every machine, the coordinator included,
runs jobs as a node.

```bash
daleq cluster init --advertise mac.local        # on the coordinator: prints a one-time join command
daleq cluster join mac.local:7787 TOKEN --ca FP # on each other machine
daleq cluster status                            # role, coordinator, nodes and what each has
daleq cluster token                             # another join command (each works once, for an hour)
daleq cluster token --for NODE                  # a join command that re-admits NODE with a new certificate
daleq cluster remove NODE                       # revoke a node's certificates
daleq cluster leave                             # make this machine single again
daleq cluster backup-ca DIR                     # keep the CA key safe (needed to recover the coordinator)
```

- **Security.** `cluster init` creates a small certificate authority. Joining sends a certificate request with
  the token over TLS pinned to the CA fingerprint in the join command, so the token never reaches an impostor.
  A token works once, and only for a node id the cluster does not have yet; `cluster token --for NODE` makes one
  that re-admits NODE (a machine that lost its key, or was removed) and retires its earlier certificate. From
  then on every call is mutual TLS (TLS 1.3): the coordinator only answers certificates its CA signed, a node can
  only sync as itself, and `cluster remove` revokes a node's certificates at once. Nothing is installed or opened
  beyond the coordinator's listening port (`--listen`, default `:7787`). The machines of a cluster trust each
  other: any of them can submit, cancel and read any job. [SECURITY.md](SECURITY.md#clusters) says exactly what
  each member can see and do.
- **Agents need no cluster knowledge.** On a joined machine, `daleq submit`, MCP and the hook talk to the
  coordinator; the local daemon only runs that machine's node. What needs the submitter's files (the cwd check,
  a plugin's `Prepare`, the source fingerprint) happens on the submitting machine.
- **Placement.** Each node reports its OS, architecture, CPU budget, IO slots, memory, tags (`"tags"` in its
  `config.json`), plugin pools and capabilities: a built-in catalog detects git, go, python3, node, java, docker,
  xcode, ios-sim, android-sdk, cuda, directx, pwsh and msbuild with versions. A job may ask for `--os`, `--arch`,
  `--node`, `--tag`, `--memory MB` and `--needs go>=1.23` (repeatable); plugins add their own (iOS: darwin and
  ios-sim). Budgets, IO slots, memory, pools and node-scope locks are per node; `--lock NAME:cluster` is one holder
  across all machines. Among the nodes that fit, the least loaded gets the job.
- **Clear refusals.** A job no node could ever run fails at once with the reason: impossible in this cluster
  (`xcode cannot exist on linux`), or something to install on a named node (`install go>=1.24 on linux-box (it
  has go 1.23.2)`). A job that only has to wait says why in `status`, `wait`, MCP (`waiting`) and `daleq top`.
- **Snapshots: code travels with the job.** In a cluster, a job submitted from a git work tree carries a snapshot
  of it, so any node can run it: the commit, a git bundle of the commits the remote does not have yet, and a
  binary patch of everything uncommitted, untracked files included (ignored ones are not). It is built in a
  throwaway index, so your repository, index and stash are never touched. A node on another machine keeps one
  repository cache per source, fetches only what it lacks, checks the job out in a worktree of its own and runs it
  at the same relative directory; the worktree goes when the job ends. On the machine it came from a job runs in
  place. `--here` (MCP `here`) keeps a job on its own machine; jobs outside git always stay there.
- **Pipelines.** Submit a whole chain at once and it keeps moving while the agent sleeps:
  ```bash
  A=$(daleq submit --node mac --output build/app -- make app)
  B=$(daleq submit --input $A:build/app --output report.xml -- ./run-tests build/app)
  daleq fetch $B --to .          # unpack report.xml here, wherever B ran
  ```
  `--output` keeps a path or glob when the job succeeds (a missing one fails it); `--input JOB:OUTPUT[:DIR]` unpacks
  it into the next job's directory before it starts. When that job runs on the machine it was submitted from, that
  directory is your checkout itself (the job runs where you are), so the input lands in your work tree: give it a
  DIR (`--input $A:build/app:.daleq-in`) and gitignore it to keep the tree clean; on another machine it lands in the
  job's own checkout. The submit says where. `--after JOB` only orders. A downstream job waits (`after
  JOB (running)`) and is cancelled with the reason when an upstream job fails. MCP: `outputs`, `inputs`, `after`,
  and `daleq_fetch`. Outputs and input directories are relative paths that stay inside the job's directory on
  every OS (no `..`, root, drive or UNC prefix, with either slash). Unpacking, for an input or a fetch, never
  writes outside its destination: it does not pass through a symlink, one from the archive or one already there,
  and replaces an existing file or link instead of writing through it. Symlinks in outputs are kept when their
  target stays inside by its text (relative, `..` only at the start).
- **Output.** A node on another machine ships output to the coordinator in chunks by offset, and the plugin
  result with the outcome; the coordinator keeps a copy under the same log cap, so `logs`, `wait` and `status`
  work from any machine. A node that goes quiet past `lease_sec` loses its running jobs (`orphaned`), exactly as
  on one machine.

**Windows nodes.** A Windows machine joins like any other (`daleq.exe cluster join …`). Jobs run under `cmd.exe` by
default; `--shell powershell|pwsh|bash|sh|cmd` picks another and sends the job to a node that has it. Each command
tree is a Job Object, so a kill takes all of it. `daleq service install` registers a scheduled task at logon. Git
never prompts on a node: snapshot checkouts run with Git Credential Manager set to never interactive. See
[Windows](#windows) for how jobs behave there.

## Windows

daleq runs commands as the Windows shells run them and does not try to make them behave like sh. What that means
for anyone (or any agent) submitting jobs on Windows:

- **Shells.** The default is `cmd.exe`, whoever submits: a command written for bash (`;`, `$VAR`, single quotes,
  `2>/dev/null`) fails or does something else. `--shell bash` and `--shell sh` are Git for Windows' bash and sh,
  with pipefail; they are never the WSL launcher (`C:\Windows\System32\bash.exe`), which would run the job inside
  Linux. `DALEQ_BASH` (or Claude Code's `CLAUDE_CODE_GIT_BASH_PATH`) names another bash.exe. `--shell powershell` is
  Windows PowerShell 5.1, `--shell pwsh` PowerShell 7. To run something in WSL, say so: `wsl -- make test`.
- **No pipefail in cmd.exe**: a pipeline's status is its last command's.
- **`notify` and pool `heal` commands** always run under `cmd.exe`: `%DALEQ_ID%`, `%DALEQ_SLOT%`. The
  `notify: "claude"` preset runs `claude` directly, with no shell, and works the same on every OS.
- **Text encoding.** cmd built-ins and Windows PowerShell 5.1 write piped output in the console's OEM code page, so
  characters outside it come out as `?`. Programs that write UTF-8 themselves are unaffected; for the rest, use
  bash or pwsh, or begin the command with `chcp 65001 >nul & `.
- **Stopping.** A timeout, idle kill or cancel sends CTRL_BREAK to the tree, then terminates the Job Object after
  the 5 s grace. Programs that handle CTRL_BREAK and keep going (`ping` prints statistics) run out the grace. The
  exit code of a killed job is the shell's: 1 under cmd.exe, 3221225786 (0xC000013A, "ended by Ctrl+C") under
  `--shell bash`, and others elsewhere; the state and kill reason say why.
- **CRLF.** Output keeps its `\r\n`. `fail_on`, `ready_on`, `--grep`, the tail and highlights ignore the `\r`, so
  `$` anchors work.
- **Paths.** A job's directory is a Windows path (`C:\src\app`). MCP's `cwd` refuses MSYS paths (`/c/src/app`);
  the CLI gets them already converted when called from Git Bash.
- **Calling the CLI from Windows PowerShell 5.1** loses `"` inside arguments (a PowerShell bug with native
  programs); call it from Git Bash or cmd, or use MCP. A UTF-8 byte order mark that PowerShell puts in front of
  piped input is ignored by `daleq mcp` and `daleq hook`.
- **The hook without Git Bash.** Claude Code runs hook commands with Git Bash, or with PowerShell when Git Bash is
  not installed. The plugin's hook command (`daleq hook pretooluse; exit $LASTEXITCODE`) reads the same in both,
  and the hook covers Claude Code's PowerShell tool as well as Bash. It sets `"onFailure": "continue"`, so if
  `daleq` is not on PATH the tool call goes ahead (Claude Code reports a hook error) instead of being blocked.
- **Files in use.** Windows cannot delete a file that is open, so a running job's directory stays until it ends.
- **Home, and the Claude desktop app.** daleq's home is `%USERPROFILE%\.daleq`, not under AppData. The Claude
  desktop app is a packaged (MSIX) app, and Windows virtualizes AppData for every process it starts, `daleq mcp` and
  the daemon included: what they create in `%LOCALAPPDATA%` really lands in
  `%LOCALAPPDATA%\Packages\Claude_…\LocalCache\Local`, which only that app sees, and unix sockets under AppData
  fail there (`connect: An invalid argument was supplied`), even in a folder that exists for real. The user
  profile is not virtualized, so a daleq run from a terminal and one started by the Claude app share one daemon and
  one set of jobs. An older daleq's home in `%LOCALAPPDATA%\daleq` moves there by itself on the first call when
  no daemon or job runs in it (until then it stays in use); a copy of it that only the Claude app could see is
  left alone, and `daleq doctor` says it can be deleted. Set `DALEQ_HOME` to any folder outside AppData (another
  drive, `%TEMP%`) to put it elsewhere; `daleq doctor` fails with an explanation when the home is in a packaged
  app's virtualized storage. `daleq service install` keeps its launcher in `%USERPROFILE%\.daleq` too; run it
  again after upgrading so the scheduled task picks that one up.

Tests: `go test ./...` runs on Windows as on unix; the daemon, MCP and CLI suites are written for sh and stay unix
only (they also pass on Windows with sh routed to Git Bash, apart from cmd-only behaviour above).

**Access.** Nodes also detect, locally and without reading any secret, what they can reach or sign with: `ssh-key`,
`gh-auth` (GitHub CLI logged in), `codesign` (macOS signing identities) and `ios-profiles` (provisioning profiles).
A deploy or signing step asks for them like any tool: `--needs ssh-key`, `--needs codesign`. Nodes also remember
whether fetching a snapshot's remote worked, so a big repository's jobs (whose snapshot does not carry all of its
history) avoid nodes without access to it. Remote URLs lose any credentials in them before they leave the machine.
A node checks a snapshot before git sees it: the commit must be a full hex id, and the remote an `https`, `http`,
`ssh`, `git` or `file` URL, an scp-like `host:path` or an absolute path; its git may only use those transports
(`GIT_ALLOW_PROTOCOL`), so remote helpers such as `ext::` are refused.

**Moving the coordinator.** `daleq cluster move-coordinator NODE` (on the coordinator) hands the role to another
machine while jobs keep running: the new coordinator takes the whole state, every node follows it, and the old
coordinator becomes one of its nodes. If the coordinator is gone for good, run `daleq cluster move-coordinator NODE
--force --ca-key FILE` on the node taking over: it rebuilds the state from the snapshot every node keeps (refreshed
every `state_every_sec`, 300) and the CA key from `daleq cluster backup-ca`. That snapshot keeps job environment
variables by name only, so queued jobs that had any fail on takeover and need submitting again; the other nodes find it among their
peers once their coordinator has been quiet for twice `lease_sec`, and the jobs they run are adopted.

## Roadmap

Next: plugins for Android emulators and QEMU VMs, beside the iOS one. Designs that
are worth having but not built yet are in [IDEAS.md](IDEAS.md).

## License

daleq was created by Sviatoslav Kolesnyk and is licensed under the [Apache License 2.0](LICENSE): free to use, change
and share. Copies and derived works must keep the [NOTICE](NOTICE) file and mark what they changed. The licence
covers the code, not the name: a fork should use a name of its own rather than "daleq".
