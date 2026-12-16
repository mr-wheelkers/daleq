# Use

## MCP tools

An agent uses daleq through its MCP server (`daleq mcp`): `daleq_submit`, `daleq_wait` (bounded, at most 120 s per
call), `daleq_status`, `daleq_logs` (grep with context lines, time windows), `daleq_cancel`, `daleq_list`,
`daleq_fetch` (a finished job's kept outputs), `daleq_tasks` and `daleq_keep` (a server's check-in), plus
`daleq_lease`/`daleq_release` for holding a device. A call with an argument the tool does not know, or without a
required one, is an error that lists the valid names. People, and agents without MCP, use the CLI below.

## CLI

```bash
daleq submit [flags] -- CMD...      # prints the id; --wait / --until-ready to block (bounded); -q: short result, -qq: tail only on failure (a test summary line on success; --summary RE)
    # jobs get the daemon's environment: --env K=V, --pass-env NAME|PREFIX* for the shell's; --ok-exit 77
    # one CMD argument is a shell command ('make test | tail'); several reach the program as typed (-- grep "a b" f)
    --kind cpu|io  --weight N  --priority N  --key K  --force  --reuse-on GLOB
    --timeout SEC  --idle-timeout SEC  --fail-on RE  --ready-on RE
    --ready-http URL  --ready-tcp HOST:PORT  --ready-cmd CMD    # ready probes, polled; with --ready-on: whichever passes first
    --lock NAME[:shared]  --resource POOL[:N]  --env K=V  --cwd DIR  --label TEXT  --max-wait SEC  --json
daleq status [REF] [--json]          # REF = id, key, or a unique part of an id; shows the end of the output too
daleq status REF --state             # only the state, one word; exit code as daleq wait (0 succeeded … 6 still running)
daleq list [--all] [--limit N] [--label TEXT]   # active jobs and the 10 newest finished; says how many it leaves out
daleq wait REF [--max-wait SEC] [--until-ready] [-q]   # the way to wait; exit 6 = still running: run it again
daleq logs REF [--tail N | --offset N] [--follow]   # --grep RE: only matching lines, as OFFSET: line
    --grep RE -C N                   # with N lines around each match; --since 2m --until 12:05: by time
daleq cancel REF
daleq top [--once] [--every SEC] [--recent N]   # live panel: nodes, running/queued jobs, pools, recent outcomes
daleq watch [--scope auto|session|dir|all] [--waited] [-v]   # one line per job that ends or becomes ready, until stopped
daleq lease POOL [--wait SEC]        # take a device for yourself (plugins.md); daleq release ID gives it back
daleq prune
daleq service install|uninstall|status   # optional: keep the daemon always on (launchd agent / systemd user unit)
daleq update [TAG] [--yes] [--dry-run]   # install a release on this machine (install.md); asks first
daleq cluster update [TAG] [--node NODE]   # the same on every machine of a cluster (cluster.md)
```

## Several arguments after `--`

They are a program and its arguments, not shell syntax: daleq quotes each one for
the shell that will run the job, so `$(…)`, `` ` ``, `;`, `&`, `|` and `%VAR%` inside an argument stay text. That
shell is `--shell`, else the default of `--os` (cmd.exe on Windows, sh elsewhere). If neither is given and an
argument needs quoting, the job is pinned to the client's own default shell (cmd.exe from Windows, sh from
elsewhere), so in a cluster it runs on a node with that shell; with `--node` and no `--shell` or `--os`, submit
refuses instead. cmd.exe has no safe way to receive `"`, `%`, `!` or a line break inside an argument, so under
cmd those arguments are refused (exit 64): pass the whole command as one argument written for cmd, or use
`--shell bash` or `--shell pwsh`. One argument is always a shell command, run as written.

## Configuration

Configuration lives in `config.json` in daleq's home. Every key is optional: `cpu_budget`, `io_slots`,
`aging_minutes`, `starvation_minutes`, `max_timeout_sec`, `reuse_hours`, `retain_days` (7; finished jobs and their
logs are pruned after this), `build_output_days` (7) and `build_output_gb` (20) ([build folders](#build-folders); `-1` = no
such limit), `poll_millis`, `orphan_grace_sec`, `lease_sec` (30), `lost_grace_sec` (300; how long a lost node's jobs
wait for it before they are orphaned, `-1` = not at all), `no_local_node`, `max_log_mb` (200 per
job, keeping head and tail; `-1` = no cap), `lease_ttl_sec` (120), `lease_lapse_sec` (900), `lease_max_sec` (7200)
(agent leases, [plugins.md](plugins.md)), `plugins` (per-plugin settings, [plugins.md](plugins.md)), `ready_hosts` (hosts besides this machine that ready
probes may reach; none), `discovery` (`"off"`: do not ask or answer on the local network where a cluster's coordinator is; see
[cluster.md](cluster.md)), `updates` (`"off"`: as a node, refuse the updates its coordinator offers; see
[cluster.md](cluster.md)), and for a [cluster](cluster.md)'s coordinator `state_every_sec` (300)
and `max_blob_mb` (4096, the largest blob a member may upload).

## Build folders

On the machine you submit from, a job runs in your project, as you would run it yourself: its build goes where
it would go anyway (`target/`, `build/`…), and daleq never cleans there.

A machine that runs jobs for [other machines of a cluster](cluster.md) keeps everything of theirs inside daleq's
folder ([Home](#home)), and cleans up there and nowhere else. Each job runs in a checkout that goes when it ends,
and builds in its project's build folder, `builds/<project>` in daleq's folder, which stays between jobs so their
builds are warm: `$DALEQ_BUILD` names it, and Cargo builds into it (`CARGO_TARGET_DIR` points there unless the
job sets it). Such a job may not send its Cargo build anywhere else: one whose command or environment sets
`CARGO_TARGET_DIR` outside daleq's folder is refused, with the reason. A build folder goes when no job has used
it for `build_output_days` (7), and, least recently used first, while they take more than `build_output_gb` (20)
in all; never while a job or a build is using it. To keep a file of a build, declare it with `--output`.

daleq cannot see what a script does: a job that writes elsewhere by other means leaves that behind. `daleq doctor`
shows how much the build folders take, and warns when the disk of daleq's folder is nearly full.

## Home

Home, daleq's folder, is `$DALEQ_HOME`, else the folder chosen with `daleq home PATH` (`/daleq-setup` asks), else
`~/Library/Application Support/daleq` (macOS), `$XDG_STATE_HOME/daleq` or `~/.local/state/daleq` (Linux), or
`%USERPROFILE%\.daleq` (Windows; out of AppData, see [Windows](windows.md)).

```bash
daleq home             # where it is, and how full its disk is
daleq home --disks     # this machine's disks, with a folder suggested on each
daleq home /Volumes/Fast/daleq   # move it there: a new or empty folder, while no job runs
```

Moving stops the daemon, moves job records, configuration and cluster keys, and deletes caches (stored files,
repository caches, build folders) rather than copying them. The chosen folder is written down in `home.path` in
the default place, where every daleq process looks; on a disk that is not connected daleq stops with a message
rather than starting an empty folder elsewhere. A service that sets `DALEQ_HOME` keeps its folder: reinstall it
after unsetting it. The
socket is `daleq.sock` there, or `$DALEQ_SOCKET`; when the home path is too long for a unix socket (~104 bytes), daleq
uses `<hash>.sock` in a short directory only you can open: `$XDG_RUNTIME_DIR/daleq` when that is set (a client and its
daemon must then see the same `XDG_RUNTIME_DIR`), else `/tmp/daleq-<uid>`. Clients refuse to connect when that
directory is not yours, is a symlink, or is open to others, since someone else could then be listening there.
`daleq stop` stops the daemon; the next call starts it again.

## Keeping the machine awake

While daleq has a build, test or other job that ends by itself (running, or queued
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

## Watching

`daleq top` redraws a panel in place every second: each node's CPU and IO use, running jobs with
their phase, progress counts, slots and how long they have been quiet, the queue in order, pool health (free, busy, healing,
broken) and the last finished jobs. Ctrl-C quits. With `--once`, or when stdout is not a terminal, it prints one
frame, for scripts and agents. It never starts a daemon; if none is running it says so and keeps retrying.
`NO_COLOR` turns colour off.

## Voice

A few of daleq's sentences speak with a Dalek cadence: `[daleq …] timed out after 30m0s. PROCESS GROUP
3145199 WILL BE TERMINATED.` Only a handful, and never data, JSON, MCP or hook output. `DALEQ_VOICE=plain` turns
them back to ordinary prose (set it before the daemon starts; job logs follow the daemon's setting).

## Always on (optional)

`daleq service install` registers the daemon as a launchd agent (macOS) or a systemd user
unit (Linux) that runs `daleq serve --standby`: if a daemon started on demand is already running, the service waits
and takes over when it exits. It keeps the `PATH` and `DALEQ_HOME` of the shell you install from, so re-run it after
changing those. `daleq service uninstall` stops and removes it; running jobs are never affected.

**On a Mac with Apple silicon, jobs of the service run slowly.** The launchd agent is installed with
`ProcessType` `Background`, so macOS runs the daemon and its jobs at low priority, keeps them on the efficiency
cores, and may fire their timers late (up to about 200 ms with the screen locked). Measured once on an M4 with 4
performance and 6 efficiency cores: a test suite took 90 s as a job and 15 s with application policy, about 7
times slower. Until that changes, a job that needs full speed can ask for it itself:
`daleq submit -- /usr/sbin/taskpolicy -a CMD`.

This is an open question, not a decision: `daleq service install` could write another `ProcessType` (`Standard`
or `Interactive`), or offer the choice when it installs. Nobody has checked yet that this gives jobs the
performance cores, or what it costs the person working on that Mac while jobs run.

An idea under consideration, with no code yet: choose the policy by the job's kind. A `--kind cpu` job (a build,
tests) would start with application policy, as `taskpolicy -a` gives it today, and use the performance cores. A
`--kind io` job (a download, a server, polling) would keep the background policy, since it mostly waits, and so
would not take time from the cpu jobs. Still to settle: whether that becomes the default or an option of the job
or the node, and whether Linux should get something like it (`nice` or `ionice` for io jobs).
