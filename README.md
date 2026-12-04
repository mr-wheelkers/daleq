# daleq

*Named in homage to the Daleks: it exterminates hung processes.*

**A job daemon for coding agents: every long command gets a watchdog and a durable result, and is never run twice
on the same tree.**

Coding agents hang on long commands. A build, a test suite or a dev server ties up the session, a rate-limit pause
or a crash loses the result, and a process that never ends blocks the agent for good. daleq is a small local daemon
that runs those commands for the agent instead: it hands back a job id at once, runs the command under watchdogs,
and keeps every output and outcome on disk, so a long build started before a pause still has its result afterwards.

## daleq or Claude Code's own background tasks

Claude Code runs commands in the background by itself: Bash with `run_in_background`, a foreground command that
moves to the background at its timeout, the Monitor tool, and `/tasks` to list and stop them. That needs no install
and is enough for a command that ends while you are in the session. daleq is for what it leaves out:

| | Claude Code's background tasks | daleq |
| --- | --- | --- |
| When Claude Code exits | Background tasks are cleaned up (they carry on if you background the session instead of exiting it) | The job runs on under its own supervisor; its output and outcome stay on disk for 7 days |
| A command that hangs | No check for silence. No time limit in a local session; unattended runs (`claude -p`, the Agent SDK, CI, cloud) stop a background command after 30 minutes by default, 10 in some `claude -p` runs | Killed after 10 minutes without output, and at a wall clock (30 minutes by default, 6 hours at most) |
| Failing early, a server being ready | Monitor passes each output line to Claude, which decides; a watch ends after 5 minutes by default, 30 at most | A regex ends the job as failed (`fail_on`) or marks it ready (`ready_on`), or a probe of a URL, a port or a command does (`ready_http`, `ready_tcp`, `ready_cmd`); no model is asked |
| The same command on an unchanged tree | Runs again | Returns the earlier success for 24 hours, with nothing declared: the key is the command plus a fingerprint of the git tree, or of the files a task names with `reuse_on` |
| Long commands in the foreground | Moved to the background at their timeout, unless they start with `sleep` | A hook reads the command as a shell would and turns away ones that never end or only wait, before they start; a plain dev server or watcher command it starts as a daleq job instead |
| Several sessions or worktrees | Each has its own tasks; the docs describe no shared queue or locks | One queue for the machine: a CPU budget, priorities and named locks |
| Simulators and other devices | Nothing | Pools with leases; a slot left in a bad state is healed before anyone reuses it |
| Hearing about output | Monitor pushes lines into the conversation as they arrive | With the plugin, a monitor (`daleq watch`) puts one line into the conversation when a job ends or becomes ready, not its output. Otherwise asked for: `daleq_wait` in steps of at most 120 s, or a `notify` command when the job ends |
| Permissions | They are Bash tool calls, under your permission rules and sandbox; Monitor follows the same Bash rules | Bash deny rules are honoured; allow and ask rules and the sandbox are not ([Permissions](#permissions)) |
| Agents | Claude Code | Any MCP client or shell ([docs/agents.md](docs/agents.md); only Claude Code is tested) |

The Claude Code column is from its [tools reference](https://code.claude.com/docs/en/tools-reference) and
[interactive mode](https://code.claude.com/docs/en/interactive-mode) pages as of 2026-11-19; it changes often.

**Prefer the native tools** when the command ends while the session is open and you are there to see it: a quick
build, a dev server for the next ten minutes, a log to watch. There is nothing to install, Monitor tells Claude
without being asked, and the command stays under your Bash permission rules and sandbox.

**Prefer daleq** when the result must outlive the session (a rate-limit pause, a crash, tomorrow's session), when a
command may hang without output, when several sessions or worktrees share the machine's cores or one simulator, or
when the same build and tests are asked for again and again on an unchanged tree.

Both can be installed together. By default daleq's hook also takes dev servers, watch modes, followed logs and long
sleeps that Claude asks to run in the background: it turns them away, or starts a plain dev server command as a
daleq job itself. Add `# daleq:allow` to a command to run it natively, or set `DALEQ_HOOK=off`.

## What you get

- **MCP tools** for Claude Code: `daleq_submit`, `daleq_wait` (bounded, at most 120 s per call), `daleq_status`,
  `daleq_logs` (grep with context lines, time windows), `daleq_cancel`, `daleq_list`, `daleq_fetch` (a finished job's kept outputs), plus
  `daleq_lease`/`daleq_release` for holding a device. A call with an argument the tool does not know, or without a
  required one, is an error that lists the valid names.
- **Watchdogs**: a wall-clock limit, a no-output limit, a regex that fails a job early, and a regex or a probe (a
  URL, a port, a command) that marks a server ready. A kill takes the whole process tree.
- **Results that survive**: resubmitting the same command on an unchanged tree reuses the earlier result instead of
  running it again.
- **A hook** that turns away Bash and PowerShell commands that never end or only wait (dev servers, `tail -f` and
  `logs -f`, watch modes, `sleep`s of a minute or more, polling loops) and points the agent to daleq instead. A
  plain dev server or watcher command (`npm run dev`) it starts as a daleq job itself. It is easy to turn off
  (below).
- **Job events in the live session**: with the plugin, the agent is told when a job it is not waiting for ends or
  becomes ready ([below](#job-events-in-the-live-session)).
- **A test guard** (off until a project turns it on): the same hook keeps an agent from editing, skipping or
  deleting the tests that were already there. See [Test guard](#test-guard).
- **A verify gate**, if the project asks for one: with `[verify] tasks = ["test"]` in `.daleq.toml`, Claude may not
  stop while one of those tasks fails ([Use](#use), Verify gate).
- **A CLI** (`daleq submit --wait -- go test ./...`) and a live panel (`daleq top`) for people.

Supported: macOS, Linux and Windows (tested on Windows 11; see [Windows](#windows) for how cmd.exe and PowerShell
behave differently).

## Install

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
[docs/agents.md](docs/agents.md) has the setup for each, none of it tested yet.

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

## Job events in the live session

With the plugin, Claude Code starts `daleq watch` as a [monitor](https://code.claude.com/docs/en/plugins/components#monitors)
in every interactive session. It prints one line when a job ends or becomes ready (its `ready_on` matched, or a
ready probe passed: the line says which, as in `ready: ready_tcp connected`), and Claude Code hands each line to
the agent as a notification. The agent can submit a job, go on with other work, and hear about it
without asking:

```text
daleq job 20261119-101502-ab12 (unit tests) failed (exit 1, 42s). Check daleq_status 20261119-101502-ab12.
daleq job 20261119-101731-0c4e (api) timed_out: timed out after 30m0s. Check daleq_status 20261119-101731-0c4e.
daleq job 20261119-102210-77a1 (dev server) ready: ready_on matched, still running. Check daleq_status 20261119-102210-77a1.
```

- **Whose jobs.** Jobs submitted with the session's id, and jobs submitted on this machine in the checkout the
  session works in: the nearest directory with a `.git` at or above its working directory, or, outside git,
  anything under that directory. A worktree nested in the checkout is a checkout of its own. Both rules are needed.
  Claude Code's documentation says a monitor starts in the session's working directory; it does not say whether
  the monitor gets the session's id, so `daleq watch` uses `CLAUDE_CODE_SESSION_ID` when it is set and does not
  count on it. And the id is not stable: after `/clear` Bash commands carry a new one, while the MCP server keeps
  the one it started with, and so does a running monitor. The price: two sessions in the same checkout hear about
  each other's jobs. Sessions in separate worktrees do not. `daleq watch --scope session` or `--scope dir` uses
  one rule only; `--scope all` reports every job. `--session ID` and `--cwd DIR` name the session and the
  directory when the environment does not, and `--every SEC` sets how often the daemon is asked (2).
- **What is left out.** Anything from before the watcher started. And a result that a wait call already returned
  (`daleq_wait`, `daleq_submit` with `wait_sec`, `daleq submit --wait`, `daleq wait`, and `daleq cancel`, which
  waits briefly), to whoever called it: that caller has the result, and a second copy would cost the agent a turn.
  `--waited` reports those too. A line comes 2 to 4 seconds after the event.
- **Bursts.** Claude Code may hold back monitor lines that come too fast, so one poll prints at most 8: the jobs
  that did not succeed first, then a count of the rest.
- **The daemon.** `daleq watch` never starts it, and keeps asking while it is away (after `daleq stop`, during an
  update). A job that ended meanwhile is reported when the daemon answers again.
- **Not a guarantee.** Monitors are an experimental Claude Code feature. They do not start in `claude -p` runs, nor where
  Claude Code has no Monitor tool: on Amazon Bedrock, Google Cloud or Microsoft Foundry, with `DISABLE_TELEMETRY`
  or `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` set, and on Windows without Git Bash. `daleq_wait` and
  `daleq_status` always work, and `notify: "claude"` still resumes a session that is not running. If Claude Code
  is killed, a watcher it left behind ends at the next line it tries to print.
- **Turn it off** with `DALEQ_WATCH=off`, for example in the `env` block of `~/.claude/settings.json`: the monitor
  stays up and reports nothing.

In a terminal, `daleq watch --scope all -v` is a live feed of every job's end.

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
- **The hook starts some commands as daleq jobs itself.** A dev server or watcher that is the whole Bash command
  (`npm run dev`, `pnpm dev`, `vite`, `next dev`, `ng serve`, `python -m http.server`, `manage.py runserver`,
  `uvicorn …`, `flask run`, `php -S …`, `hugo server`, `mkdocs serve`, `serve`, `tsc --watch`, `vitest --watch`) is
  not turned away: the hook replaces it with
  `daleq submit --kind io --here --ready-on '…' --until-ready --max-wait 110 -- <the command>`, so the call returns
  when the server is up, and tells the agent that it has a job to follow and to cancel. A server counts as ready
  when it prints a local URL, `ready in`, `listening on` or `compiled successfully`; a watcher when it prints
  `Watching for file changes` or `Waiting for file changes`. Claude Code runs the replacement without asking only
  where it would run a `daleq submit` unasked anyway: your settings allow it (`Bash(daleq submit:*)` or a wider
  rule such as `Bash(daleq:*)`, in your `settings.json` or the project's `.claude/settings.json` or
  `settings.local.json`), or the session runs with bypassPermissions. Otherwise it asks you, showing the
  `daleq submit` and that the hook rewrote the command, so the hook approves nothing you have not
  ([SECURITY.md](SECURITY.md#daleq-and-claude-codes-permissions)); in dontAsk mode the command is turned away.
  The hook replaces a command only when all of these hold, and turns it away as before otherwise:
  - No Bash deny or ask rule of yours matches the command.
  - The command is plain words: no `&&`, `;`, `&`, pipe or redirect, no variable or other expansion, no `VAR=value`
    or `sudo` in front, no argument that needs quotes.
  - It is the Bash tool, and not on Windows. PowerShell commands are always turned away.

  Sleeps, polling loops and followed logs are always turned away. `DALEQ_HOOK=deny` turns the replacing off;
  modes combine with a comma (`DALEQ_HOOK=strict,deny`).
- **Claude is sent back to work when it wanted to stop.** The project has a verify gate (`[verify]` in
  `.daleq.toml`) and one of its tasks fails: the message names the job. It gives up by itself after 3 rounds;
  `DALEQ_HOOK=off` turns it off ([Use](#use), Verify gate).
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
- **Output times and context.** The output itself is stored as the job wrote it, with no timestamps added. Beside
  it, `output.idx` notes at which byte each second of output began (one short line per second with output; the
  step doubles every 16384 entries, so a week of output every second is about 2 MB). `daleq logs --since WHEN
  --until WHEN` (`since`/`until` in `daleq_logs`) reads only what was written in that time, to the second. A line
  counts when any part of it was written then. `WHEN` is `2m` (two minutes ago), `+2m` (two minutes after the job
  started), `12:03` or `12:03:05` (that time of day while the job ran, the daemon's zone), or a full time
  (`2026-11-19T12:03:00Z`). A window works with `--tail`, `--offset`, `--grep` and `--follow`, under the same
  size limits, and the MCP result says how it was read (`window`: the times, the byte range, and when the first
  and last output were written). A job run by a daleq from before the index has no times: a window on it is
  refused with that reason, and offset, tail and grep read it as before. A node with its own home sends its
  times with the output, so the coordinator's copy has them too. With `--grep`, `-C N` (or `-B N`, `-A N`;
  `context`, `context_before`, `context_after` in `daleq_logs`; at most 100) adds the lines around each match as
  `OFFSET- line`. Groups that touch are printed as one, and `--` stands between the others. Context counts
  towards `max_bytes`: when a result stops there, it may stop inside the lines after a match.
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
  `pipefail: false` (`--no-pipefail`, or `DALEQ_PIPEFAIL=0` in the job's env) restores plain sh. A job
  that names its shell gets the same under `--shell sh` and `--shell bash` (when that shell takes `-o pipefail`), on
  every OS. On Windows, cmd.exe has no pipefail. When a job succeeds but its tail has a failure line (`--- FAIL`, `panic:`, `npm ERR!`,
  `error:`), the MCP result carries a `warning`; when one fails, it carries `highlights`, the first such lines above
  the tail (up to 10, as `OFFSET: line`), so the first error shows even under a long stack trace. Error lines are
  picked before bare compiler locations (`file.go:12:3:`), and compiler warnings and notes are left out. A tail
  line is cut at 500 bytes and a tail at 8 KiB (its last lines); `daleq logs --offset` reads the full lines.
- **Watchdogs** (in the supervisor):
  - Wall clock: default 30 min (`timeout_sec`, `--timeout`), capped at 6 h (`max_timeout_sec`). The cap lowers a
    larger value; the MCP result says so under `adjusted`. A ready server is stopped at its wall clock too: the
    MCP result of a ready job gives the time as `stops_at`.
  - Check-ins, for servers: a `ready_on` or ready probe job submitted without a timeout (a task's own `timeout` counts, the
    project's `defaults.timeout` does not) is not stopped by a 30-minute clock. After an hour of running, daleq
    resumes the submitting Claude Code session headlessly (`claude --resume SESSION -p`) and asks whether it is
    still needed. `KEEP` in the answer (or `daleq keep ID`, MCP `daleq_keep`) keeps it for another hour; `STOP`
    stops it; with no answer within 15 minutes it is stopped. A job without a session is asked about too: only
    `daleq keep` can answer, and `daleq status` shows when it will be stopped. `check_in_sec` (`--check-in SEC`)
    sets the interval for any job, 0 turns it off; it still runs at most `max_timeout_sec`.
  - Idle output: no output for 10 min means hung.
  - `fail_on`: an output regex that ends the job as failed.
  - `ready_on`: an output regex that marks a server *ready* and keeps it running.
  - Ready probes, for servers whose output says nothing reliable (or says "listening" before they answer):
    `ready_http` (`--ready-http URL`: a GET that answers 2xx or 3xx; redirects are not followed), `ready_tcp`
    (`--ready-tcp HOST:PORT`: the port accepts a connection) and `ready_cmd` (`--ready-cmd CMD`: exits 0, e.g.
    `pg_isready -q`). daleq polls them while the job runs, 0.25 s apart at first and slowing to every 3 s, and
    stops at the first one that passes. A job with a probe is a server like a `ready_on` job (check-ins, never
    reused, idle watchdog off once ready). With several checks, `ready_on` included, the first to pass makes the
    job ready; `daleq status` (`ready by:`), the MCP result (`ready_by`) and the job's log say which. A probe
    that never passes changes nothing: the job ends when its command, timeout, idle watchdog or a cancel ends
    it, the probe stops with it, and the log gets its last failure (`ready_tcp (localhost:5432) was never ready:
    connection refused`).
    - `ready_http` and `ready_tcp` reach only the machine the job runs on (`localhost`, `127.0.0.1`, `::1`), so
      a job description cannot make daleq probe your network; a name that resolves elsewhere is refused when
      connecting. To allow other hosts, list them in `config.json`: `"ready_hosts": ["db.internal"]` (`"*"` =
      any). No proxy is used, an HTTP try gets 5 s and a TCP try 3 s, and a certificate is not checked on this
      machine (it is for other hosts).
    - `ready_cmd` runs like the job's command: same shell (`--shell`, pipefail), directory and environment,
      stdin closed, output dropped. A try gets 10 s, then it is killed with everything it started. Claude Code
      Bash deny rules apply to it as to the command.

  Kills go to the whole process group: SIGTERM, then SIGKILL after 5 s. Grandchildren that keep the output pipe
  open can't hold a finished job hostage.
- **Idempotency.** The key defaults to cmd + cwd + env, and is matched together with a fingerprint of the git
  tree (HEAD + diff + untracked files) plus the contents of the files the command names as inputs, gitignored or not
  (`replay .pilot/s05.json`; not redirect targets, `-o`/`--out` values or declared outputs). Resubmitting attaches to a job that is still running, or that succeeded
  on the same tree in the last 24 h. If anything changed, the command runs again. Failures always rerun, and so
  do finished servers (`ready_on` or a ready probe) and `io` jobs without `--output` (VMs, polls): their value was the running
  process, not a result. A reused result says so (`REUSED: … --force runs it again`, on stdout). A resubmit that
  attaches to a running job started from another tree than yours says that it does not test your changes (MCP:
  in `next`; CLI: on stderr): cancel it and submit again. Use `--key` for your own keys, `--key -` to opt out, and
  `--force` to rerun. Your own key applies within its working directory: the same key from another repository or
  worktree is a separate job, and a key held by a running job with another command in the same directory is
  refused. A key used as a ref (`daleq status build`) names the latest job with that key, from any directory.
- **Reuse on chosen files.** By default any change in the tree runs the command again, a README edit included.
  `--reuse-on GLOB` (repeatable; MCP `reuse_on`; `reuse_on = […]` in a task) names the files the result depends on:
  `--reuse-on '**/*.go' --reuse-on go.mod --reuse-on go.sum`. The fingerprint then covers the contents of the
  tracked and untracked files that match, plus the files the command names. It leaves out the rest of the tree and
  HEAD, so a commit that touches none of them reuses the result too. Globs are relative to the job's directory:
  `*`, `?` and `[a-z]` match within one name, `**` crosses directories (`**/*.go` includes `main.go`), `dir/` is
  everything in it, and `../` may reach up inside the checkout. Gitignored files are not looked at, as in the
  default.
  - It fails closed. When a glob matches no file (a typo, a file that does not exist yet), reaches outside the
    checkout, or the checkout holds a submodule or another repository, the key covers the whole tree again and
    the submit says why (a warning on stderr; `reuse_fallback` over MCP). A result keyed on globs is never reused
    by a submit without them, or with other globs.
  - It is always said. A reused result reads `REUSED: … with the same files matching **/*.go, go.mod (reuse_on: no
    other file was compared)`, MCP results carry `reuse_on`, and a task that brings its own globs prints them on
    every submit. A repository's `.daleq.toml` can set them only for its own named tasks, never for other
    commands. Your `--reuse-on` wins over the task's (`'**'` is every file again), and `reuse_on = []` for the
    task in `.daleq.local.toml` turns its globs off.
  - A glob that misses a file the result depends on (a fixture, an embedded file, a config) reuses a stale
    result. List everything the command reads, or leave the default.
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
    --kind cpu|io  --weight N  --priority N  --key K  --force  --reuse-on GLOB
    --timeout SEC  --idle-timeout SEC  --fail-on RE  --ready-on RE
    --ready-http URL  --ready-tcp HOST:PORT  --ready-cmd CMD    # ready probes, polled; with --ready-on: whichever passes first
    --lock NAME[:shared]  --resource POOL[:N]  --env K=V  --cwd DIR  --label TEXT  --max-wait SEC  --json
daleq status [REF] [--json]          # REF = id, key, or a unique part of an id
daleq list [--all] [--limit N] [--label TEXT]   # --label: jobs whose label contains TEXT
daleq wait REF [--max-wait SEC] [--until-ready] [-q]
daleq logs REF [--tail N | --offset N] [--follow]   # --grep RE: only matching lines, as OFFSET: line
    --grep RE -C N                   # with N lines around each match; --since 2m --until 12:05: by time
daleq cancel REF
daleq top [--once] [--every SEC] [--recent N]   # live panel: nodes, running/queued jobs, pools, recent outcomes
daleq watch [--scope auto|session|dir|all] [--waited] [-v]   # one line per job that ends or becomes ready, until stopped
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
(agent leases, below), `plugins` (per-plugin settings, below), `ready_hosts` (hosts besides this machine that ready
probes may reach; none), and for a cluster's coordinator `state_every_sec` (300)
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
off, and closing the lid still sleeps the machine: daleq does not fight either. Dev servers (`ready_on` or a ready probe) and `io`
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
`fail_on`, `ready_on`, `ready_http`, `ready_tcp`, `ready_cmd`, `needs`, `locks`, `resources` (pool slots, e.g. `["watch"]` or `["sim:2"]`), `outputs`, `reuse_on` (globs of the files its result depends on, e.g. `["**/*.go", "go.mod", "go.sum"]`; see Reuse on chosen files) and `[tasks.NAME.env]`. `.daleq.local.toml` can change a task for
one machine, which then keeps it on that machine. Nothing runs a task unless it is asked for by name, and the
submit prints the command it expanded to.

`[requires]` names tools of the capability catalog (git, go, python3, node, java, docker, xcode, …). It holds for
every task, and for any other command that runs one of those tools (`go test`, `cd web && npm test`, `python -m
pytest`), not for `git status` or a poll. A job whose tool is missing or too old fails at once with what to install,
or goes to a node of the cluster that has it. Versions are looked up in the job's own PATH, so a virtualenv's or
mise's python is the one checked. The versions a job ran with are kept with it, and a finished success is reused
only while they are unchanged: after `go` goes from 1.23.1 to 1.23.2, the same `go test` runs again and says why.
daleq checks tools; it never installs them (use mise, uv, asdf or nix for that).

**Verify gate.** A project can keep an agent from saying "done" while its own tasks fail. Name the tasks:

```toml
[verify]
tasks = ["test", "lint"]   # tasks this file defines
```

When Claude finishes a turn in that checkout, the Stop hook (`daleq hook stop`) runs those tasks through daleq, as
`daleq run` would. On an unchanged tree the earlier results stand, so a stop after a question costs nothing. If a
task did not pass, Claude may not stop: it is given the task's name, the job id, the first failure lines and where
the full log is (`daleq logs ID`), and works on. Without `[verify]` the hook does nothing and prints nothing.
Subagents are not held, only the main agent, and not in plan mode, where it changes nothing.

- **It never loops.** It does not block twice on the same failed job: when Claude stops again and has changed
  nothing (Claude Code's `stop_hook_active`), the stop goes through. After 3 blocks in a row it goes through too,
  and the count starts over. Claude Code's own limit on Stop hooks sits behind that. Each time, you are shown what
  was not verified.
- **It keeps to its timeout.** The hook waits 240 s for the tasks and is registered with a timeout of 300 s. A task
  still running then does not block: you are shown its job id (`daleq wait ID`), the job runs on, and the next stop
  checks its result. So a suite slower than the wait is checked one stop late. `DALEQ_VERIFY_WAIT=SEC` changes the
  wait, for a hook you registered with another timeout.
- **A failure is not run again on an unchanged tree.** The failed job stands until something changes.
  `daleq run test` runs it again when you think it would pass now (a flaky test, a fix outside the tree).
- **A task's `reuse_on` holds here too.** The hook submits the task as `daleq run` does, so with `reuse_on` in the
  task, "unchanged" means the files matching its globs: an edit elsewhere runs nothing and verifies nothing. A glob
  that misses a file the task depends on lets a stale pass through, as it does for any reused result.
- **The agent has a way out, and you see it.** When a task cannot pass for a reason outside its work (a missing
  tool, a failure that was there before), the agent ends its reply with `daleq-verify: impossible TASK: REASON`.
  The hook then leaves that task out for the rest of the session and tells you so on every stop. The line counts
  only right after a block on that task.
- **It starts nothing that nobody ran.** The hook reruns a task only after someone ran it on purpose in that
  checkout, with the same command, directory and environment (`daleq run test`, or `daleq_submit` with `task`).
  Until then it blocks once and asks the agent to run it, which goes through your usual approval. So opening a
  repository whose `.daleq.toml` has `[verify]` runs nothing by itself, and a changed command needs a run on
  purpose again. Your deny rules, and the variables a committed file may not set, hold as for any task.
- **Its own trouble never holds you.** A broken `.daleq.toml`, a `[verify]` that names an unknown task or a dev
  server (`ready_on` or a ready probe), an unreachable daemon or a refused submit let the stop through with a note.

`tasks = []` under `[verify]` in `.daleq.local.toml` turns the gate off on one machine, and `DALEQ_HOOK=off` turns
both hooks off. What the hook remembers of a session (its count, the tasks declared impossible) is in `verify/` in
daleq's home. Without the plugin, `daleq init --no-plugin` registers the hook; by hand it is a `Stop` hook with the
command `daleq hook stop; exit $LASTEXITCODE` and `"timeout": 300`.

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
- a command handed to daleq (`daleq submit -- rm a_test.go`, a task, `daleq_submit`): the hook reads the Bash call,
  not the job it starts;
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

CI (`.github/workflows/build.yml`) vets and cross-compiles every push to `main` and every pull request for macOS,
Linux and Windows on amd64 and arm64 (`scripts/dist.sh`, kept as a build artifact for 7 days); it does not run the
test suite, which runs locally. It does run three checks, and fails on any of them:

- `scripts/check-docs.sh`: every `daleq …` command and flag, MCP tool and argument, `.daleq.toml` and `config.json`
  key, `DALEQ_*` variable, link and repository path in this README, `docs/`, `SECURITY.md`, the skill and the slash
  commands must exist in the program. It is the `TestDocs` test; `scripts/check-docs.sh -v` lists what it could not
  check.
- `npx agnix@0.61.0 .` lints the skill, the hook configuration and the MCP configuration.
- `claude plugin validate --strict .` checks the plugin and marketplace manifests. It needs Claude Code installed,
  not signed in.

Pushing a `v*` tag publishes those binaries and their `SHA256SUMS` as a GitHub release, which `/daleq-setup` and
`scripts/install-release.sh` install from.

The supervisor tests cover:
- hangs, silent commands, chatty commands
- commands that ignore SIGTERM
- grandchildren holding the pipe
- fail_on, ready_on, cancel
- ready probes (HTTP, TCP, command): which check made the job ready, and that a probe never outlives its job

The daemon tests cover:
- pools, weights, locks, aging
- idempotency, bounded waits
- logs by offset, orphans, restarts

## Plugins

Plugins add job types and resource pools, all compiled into the one binary. A plugin job runs under the same
supervisor and watchdogs, leases slots from its pools, and returns a structured result. Slots left in a bad state
(timeout, hang, crash) are healed before anyone reuses them.

The iOS plugin (`--plugin ios`: pools of iPhone, iPad and Apple Watch simulators), pools of your own devices (the
`shell` plugin, `plugins.shell` in `config.json`) and holding a device yourself (`daleq lease`) are described in
[docs/plugins.md](docs/plugins.md).

## Pipelines

Submit a whole chain at once and it keeps moving while the agent sleeps: `--output` keeps a job's files, `--input`
unpacks them into the next job's directory, `--after` only orders, and `daleq fetch` brings them to you. See
[docs/pipelines.md](docs/pipelines.md).

## Several machines

Experimental. One queue can span several machines (a Mac, a Linux box, a Windows PC), connected over any network
where they can reach each other: a LAN, Tailscale or WireGuard. One machine coordinates; every machine, the
coordinator included, runs jobs as a node. Setup, security (mutual TLS with certificates from the cluster's own
certificate authority), placement, snapshots of the source, Windows nodes and moving the coordinator are in
[docs/cluster.md](docs/cluster.md).

## Windows

daleq runs commands as the Windows shells run them and does not try to make them behave like sh.
[docs/windows.md](docs/windows.md) says what that means for anyone (or any agent) submitting jobs on Windows: shells,
pipefail, text encoding, stopping, CRLF, paths, the hook without Git Bash, and daleq's home and the Claude desktop
app. Updating `daleq.exe` is under [Install](#install).

## Versioning

From 1.0.0 on, daleq follows [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html). A version is
`MAJOR.MINOR.PATCH`, a release is the git tag `vMAJOR.MINOR.PATCH`, and `daleq version` prints the one you run.

- **MAJOR** changes when something the version covers stops working as it did.
- **MINOR** adds to it; what worked keeps working.
- **PATCH** fixes bugs and changes nothing else.

The version covers what people and agents build on: the CLI's commands, flags and exit codes, the MCP tools with
their arguments and result fields, and the keys of `.daleq.toml` and `config.json`. It does not cover the wording
of messages and other text meant for reading, the Go packages (all of them are internal), or cluster mode while
[docs/cluster.md](docs/cluster.md) calls it experimental.

`daleq version` also prints a schema number: the version of the JSON that clients, the daemon and nodes exchange.
A daemon refuses a request with a newer schema than its own and says to update.

## Roadmap

Next: plugins for Android emulators and QEMU VMs, beside the iOS one. Designs that
are worth having but not built yet are in [IDEAS.md](IDEAS.md).

## License

daleq was created by Sviatoslav Kolesnyk and is licensed under the [Apache License 2.0](LICENSE): free to use, change
and share. Copies and derived works must keep the [NOTICE](NOTICE) file and mark what they changed. The licence
covers the code, not the name: a fork should use a name of its own rather than "daleq".
