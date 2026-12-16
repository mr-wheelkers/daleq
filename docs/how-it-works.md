# How it works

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
  runs a node as its own process. A node that stops syncing for `lease_sec` counts as lost, and its running jobs end as
  `orphaned` once it stayed lost for `lost_grace_sec` more; `daleq nodes` lists the nodes and when each last synced. Nodes can also be other machines: see
  [Several machines](cluster.md).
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
