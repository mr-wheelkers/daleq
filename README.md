# taskd

A local task runner for coding agents. Agents hand it commands and get a job id back at once. A daemon runs the
commands under watchdogs and keeps every output and outcome on disk. An agent never blocks on a process for
hours, and a long build started before a rate-limit pause still has its result afterwards.

```
taskd submit --wait -- go test ./...      # foreground, hands back after 9 min at most (exit 6 = still running)
taskd wait 20261104-102825-2af8           # pick it up again
```

Claude Code sessions use it through MCP tools (`taskd_submit`, `taskd_wait`, `taskd_status`, `taskd_logs`,
`taskd_cancel`, `taskd_list`). A PreToolUse hook turns away Bash commands that wait or never end and points the
agent to taskd.

## How it works

```
 agents ── MCP / CLI ──▶ taskd daemon ── starts ──▶ taskd supervise <id> ──▶ sh -c CMD (own process group)
            unix socket   queue, pools,             one per job, detached:      stdin=/dev/null, CI=true
                          locks, keys               watchdogs, output.log,
                                                    status.json
```

- **The daemon** queues jobs, schedules them and answers clients over a unix socket (`taskd.sock` in taskd's
  home). Requests are schema-versioned JSON lines. The first client call starts the daemon if it isn't running.
- **A supervisor per job** owns the command. It runs detached, so restarting or crashing the daemon never kills a
  job. Everything about the job lives in `jobs/<id>/`: `job.json` (the daemon's record and event history),
  `status.json` (the supervisor's), `output.log`. A restarted daemon reads them and carries on. A job whose
  supervisor vanished without an outcome becomes `orphaned`, and its leftover processes are killed.
- **Output cap.** A job's output is capped at `max_log_mb` (default 200). `output.log` keeps the first half and
  then stops growing; the rest goes to rolling `output.<offset>.seg` files, of which the newest quarter to half of
  the cap is kept. The middle is dropped. Log offsets always count the full output, so `taskd logs --offset` and
  `--follow` keep working, and they print a `[taskd] N bytes of output dropped` line where the gap is. Status
  shows the dropped byte count.
- **Scheduling.** There are two pools, as in .NET's CPU-bound vs. async-I/O split:
  - `cpu` jobs share a weight budget (default: core count). A full build might be `weight 4`, lint `1`.
  - `io` jobs (downloads, servers, polling) take one of 32 slots.

  Higher `priority` runs first, and queued jobs gain one point per 5 minutes, so nothing starves. Small CPU jobs
  back-fill around a big one until it has waited 10 minutes; after that the pool drains for it. Named `locks`
  (`exclusive` or `shared`) keep, e.g., two `npm install`s out of the same `node_modules`.
- **Watchdogs** (in the supervisor):
  - Wall clock: default 30 min, capped at 6 h.
  - Idle output: no output for 10 min means hung.
  - `fail_on`: an output regex that ends the job as failed.
  - `ready_on`: an output regex that marks a server *ready* and keeps it running.

  Kills go to the whole process group: SIGTERM, then SIGKILL after 5 s. Grandchildren that keep the output pipe
  open can't hold a finished job hostage.
- **Idempotency.** The key defaults to cmd + cwd + env, and is matched together with a fingerprint of the git
  tree (HEAD + diff + untracked files). Resubmitting attaches to a job that is still running, or that succeeded
  on the same tree in the last 24 h. If anything changed, the command runs again. Failures always rerun. Use
  `--key` for your own keys, `--key -` to opt out, and `--force` to rerun.
- **Bounded waits.**
  - A server-side `wait` blocks at most 120 s.
  - `taskd submit --wait` / `taskd wait` block at most `--max-wait`: default 540 s, under an agent's 10-minute
    shell timeout. They exit 6 if the job is still running.
  - Every response carries the job's `submitted_at`, `started_at`, `ready_at` and `finished_at` (RFC 3339, UTC),
    exit code, kill reason, queue position, output size and, once finished, the last 30 lines.

Exit codes: 0 succeeded, 1 failed, 3 timed out / idle-killed, 4 orphaned or daemon unreachable, 5 cancelled,
6 still running.

## Install

Needs Go 1.22+. macOS and Linux are tested. Windows builds, but tree-kill uses `taskkill /T` until Job Objects
land (see [PLAN.md](PLAN.md)).

```bash
scripts/install.sh            # builds taskd into ~/.local/bin (PREFIX=… to change); re-run to update
```

As a Claude Code plugin: this repository is a plugin and a one-plugin marketplace. Run `/plugin marketplace add
mr-wheelkers/daleq`, then `/plugin install taskd@daleq`, then `/taskd-setup`.
The plugin brings:
- the MCP server (`taskd mcp`)
- the PreToolUse hook (`taskd hook pretooluse`; `TASKD_HOOK=off` disables it, `# taskd:allow` in a command
  exempts it)
- the `taskd` skill
- `/taskd-status`

Without the plugin: `claude mcp add taskd -- taskd mcp`.

## Use

```bash
taskd submit [flags] -- CMD...      # prints the id; --wait / --until-ready to block (bounded)
    --kind cpu|io  --weight N  --priority N  --key K  --force
    --timeout SEC  --idle-timeout SEC  --fail-on RE  --ready-on RE
    --lock NAME[:shared]  --resource POOL[:N]  --env K=V  --cwd DIR  --label TEXT  --max-wait SEC  --json
taskd status [REF] [--json]          # REF = id, key, or a unique part of an id
taskd list [--all] [--limit N]
taskd wait REF [--max-wait SEC] [--until-ready]
taskd logs REF [--tail N | --offset N] [--follow]
taskd cancel REF
taskd prune
taskd pools [--json]  |  taskd pools reset POOL/SLOT
taskd service install|uninstall|status   # optional: keep the daemon always on (launchd agent / systemd user unit)
```

**Resource pools.** Devices that one job at a time may use (simulators, emulators, VMs) go in pools. Describe them
in `config.json` with their slot ids and an optional heal command, which gets `TASKD_POOL` and `TASKD_SLOT`:

```json
{"pools": {"sim": {"slots": ["4F1C…", "9A02…"], "heal": "xcrun simctl shutdown $TASKD_SLOT; xcrun simctl erase $TASKD_SLOT", "heal_timeout_sec": 300}}}
```

`taskd submit --resource sim -- ./run-ui-tests.sh` waits for a free slot and hands its id to the command in
`TASKD_SLOT_SIM` (`sim:2` leases two, comma-separated). A run that timed out, was idle-killed, cancelled or orphaned
leaves its slot dirty, and the heal runs before anyone else gets it. Three failed heals in a row mark a slot broken:
`taskd doctor` reports it, and `taskd pools reset sim/<id>` heals it again after you fix it. `taskd pools` lists
every slot. Heal logs are in `pools/` in taskd's home.

Configuration lives in `config.json` in taskd's home. Every key is optional: `cpu_budget`, `io_slots`,
`aging_minutes`, `starvation_minutes`, `max_timeout_sec`, `reuse_hours`, `retain_days` (7; finished jobs and their
logs are pruned after this), `poll_millis`, `orphan_grace_sec`, `pools` (above), `max_log_mb` (200 per job, keeping head and
tail; `-1` = no cap).

Home is `$TASKD_HOME`, else `~/Library/Application Support/taskd` (macOS), `$XDG_STATE_HOME/taskd` or
`~/.local/state/taskd` (Linux), or `%LOCALAPPDATA%\taskd` (Windows). The socket is `taskd.sock` there, or
`$TASKD_SOCKET`; when the home path is too long for a unix socket (~104 bytes), taskd uses
`/tmp/taskd-<uid>/<hash>.sock` in a directory only you can open.

**Always on (optional).** `taskd service install` registers the daemon as a launchd agent (macOS) or a systemd user
unit (Linux) that runs `taskd serve --standby`: if a daemon started on demand is already running, the service waits
and takes over when it exits. It keeps the `PATH` and `TASKD_HOME` of the shell you install from, so re-run it after
changing those. `taskd service uninstall` stops and removes it; running jobs are never affected.

## Develop

```bash
go vet ./... && go test -race ./...
```

The supervisor tests cover:
- hangs, silent commands, chatty commands
- commands that ignore SIGTERM
- grandchildren holding the pipe
- fail_on, ready_on, cancel

The daemon tests cover:
- pools, weights, locks, aging
- idempotency, bounded waits
- logs by offset, orphans, restarts

## Roadmap

taskd grows into a general runner with plugins (iOS simulators from
[simq](https://github.com/mr-wheelkers/simq), Android emulators, QEMU VMs), all in Go. See [PLAN.md](PLAN.md).

## License

MIT
