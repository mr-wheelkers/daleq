# Plan

daleq is one Go codebase: a general core plus plugins for device-bound work (iOS simulators, Android emulators,
QEMU VMs). The core owns everything generic: queue, scheduling, locks, watchdogs, persistence, bounded waits,
idempotency, MCP/CLI. Plugins own domain logic and the resources they manage.

## Phase 0 — stop simq hanging (Swift, in simq) ✅ PR open

[mr-wheelkers/simq#30](https://github.com/mr-wheelkers/simq/pull/30). Still needs `swift build && swift test` on a
Mac before merging. What it adds:
- an idle-output watchdog on xcodebuild
- `--max-wait` (default 540 s, exit 6) on `submit --wait` / `wait` / `log --follow`
- heartbeats that carry the last-output time, with a broker-side takeover of silent jobs
- `maxAttempts` 2, `build_timeout` 1800

Its behaviour is the spec for the Go iOS plugin.

## Phase 1 — daleq core ✅ v0.1 (this repo)

Done:
- daemon + detached per-job supervisor
- unix-socket JSON-lines protocol
- CLI, MCP server, PreToolUse hook, Claude Code plugin packaging
- CPU weight pool + IO pool, priority with aging, starvation guard, exclusive/shared locks
- watchdogs: wall clock, idle output, fail_on, ready_on; process-group kill with grace; non-interactive environment
- idempotency keys with a git-tree fingerprint; cancel/status/wait by key
- persistence and restart: supervisors outlive the daemon, orphan detection, pruning
- timestamps, events, queue position, exit codes, log offsets and tails in every response

Also done:
- completion callbacks (`--notify CMD`, preset `claude`), retried with backoff and persisted
- `daleq doctor`
- `daleq service install|uninstall|status`: launchd agent / systemd user unit running `serve --standby`, which
  waits for an on-demand daemon to exit and takes over (no restart loop); stopping it never touches jobs
  (`KillMode=process`, `AbandonProcessGroup`). The systemd side is unit-tested only so far.
- short private socket fallback (`/tmp/daleq-<uid>/<hash>.sock`) when the home path is too long for a unix socket
- output size cap per job (`max_log_mb`, default 200): head in `output.log`, rolling tail segments, logical offsets

Still open in phase 1, in order:
1. **Run it for real on the Mac** for a few days with the hook on, and tune the hook patterns and defaults.
   Check whether `notify: claude` (headless `claude --resume … -p`) behaves well while the interactive session is
   open. If it doesn't, switch the preset to a desktop notification.
2. ✅ **Windows Job Objects** (branch `windows-job-objects`). `taskkill /T` is gone. Every command a supervisor
   (or a notify hook) starts runs in its own Job Object with KILL_ON_JOB_CLOSE. To avoid a race, the process is
   created suspended, assigned to the job and then resumed (`proc.Started`, called right after `cmd.Start`).
   - Terminate sends CTRL_BREAK. A detached supervisor has no console, so it borrows the command's console for
     this, which reaches the whole tree whatever its process groups. The supervisor's grace period then ends with
     TerminateJobObject. GroupAlive counts the job's active processes.
   - Detach keeps the daemon and supervisors out of these jobs, and breaks away from an outer job when that job
     allows it.
   - Tested on a Windows 11 PC: `internal/proc` (Kill takes grandchildren, CTRL_BREAK, Terminate → Kill,
     a grandchild holding the pipe, with and without a console) and the Windows supervisor tests (timeout, idle,
     fail_on, cancel, grandchild holding output). The end-to-end checks also passed: `daleq submit --wait
     --timeout 3` with a `start /b` grandchild gives `timed_out` and leaves no processes, cancel works,
     supervisors survive a killed daemon, and a killed supervisor takes its tree.
   - Still open on Windows: the daemon/socket/MCP tests are `!windows` and have not run there.
     `StartTime` is not implemented, so the daemon never kills an orphaned command by pid. That is mostly moot,
     because the job dies with its supervisor. When the supervisor itself has a console (only when it is run by
     hand), CTRL_BREAK reaches only the command's own process group, and the rest waits for the kill.

## Phase 2 — plugin protocol and resource pools ✅ (branch `phase2-plugins`)

Done:
- **`internal/plugin`.** Plugins register a name, pools, `Prepare` (at submit: args, resources, locks, weight,
  timeout), `Run` and `Heal`.
- **Plugin execution in the supervisor.** `Run` gets an `Env` whose `Exec` runs each step as a watched command
  in the job's log. `Phase`, `Logf`, `Cancelled` and `Config` are available. The job's wall clock bounds
  everything (it is the context deadline), and panics become infrastructure errors.
- **Result.** It is stored as `result.json` and folded into the job (`status`, `summary`, `counts`,
  `failures[]`, `errors[]`, `artifacts`, `timings`). Exit codes follow simq: 2 = build failed.
- **Pools.** The scheduler leases ready slots next to the CPU/IO budget and locks, and starving jobs reserve
  the pool. A timeout, idle kill, cancel, orphan or infrastructure error leaves the slot dirty, and a heal job
  (priority 1000) runs before reuse. After 3 failed heals the slot is broken. Slot state survives restarts:
  slots that were busy or healing become dirty.
- **CLI and MCP.** CLI: `--plugin/--args`, `daleq pools`. MCP: `plugin`/`args`, plus `phase`/`slots`/`result`
  in summaries.

Open: child jobs (`Result.Children`) for fan-out, which iOS sharding needs.

Worth porting from a parallel pools implementation that was merged to main and then replaced by this one (see
c7ced2a): a backoff between failed heals (30 s × failures), failing a queued job with a reason once its pool has
too few usable slots (instead of waiting forever), `daleq pools reset POOL/SLOT` to heal a broken slot again after a
fix, and pools defined in config.json (slot ids plus a heal shell command) for devices without a plugin.

## Phase 3 — iOS plugin (port of simq to Go) ✅ first cut (branch `phase2-plugins`)

Done in `internal/plugins/ios`, tested on Linux against simq's fake `xcodebuild`/`xcrun` shims:
- `.simq.toml` and autodetection, plus a source fingerprint (git tree + diff + untracked; mtime walk
  elsewhere)
- build stamps per DerivedData, so an unchanged tree skips the build
- a shared/exclusive project build lock and a global build slot, taken by polling so waiting stays cancellable
  and bounded
- `build-for-testing`, then tests from a copy of the products (APFS clone on macOS)
- `test-without-building` with parallel testing off and per-test allowances
- xcresult summary, failures with exported attachments, recorded per-class durations
- one in-job retry after a simulator reboot when a run yields no results
- the `sim` pool: golden simulator + clones `simq-N`, and heal = reboot → erase → re-clone (→
  CoreSimulatorService restart if allowed). Only `simq-*` devices are touched.
- idle watchdog on every xcodebuild step (default max(900 s, test_timeout + 300 s)), timeouts as results

Still open:
1. **Run it on the Mac against a real project** (nothing here has touched real Xcode or simulators). Compare
   with simq on the same project.
2. Sharding: needs child jobs (phase 2 open item). The planner is already ported.
3. Snapshot mode (build a sha + patch in a plugin-owned checkout shared by worktrees).
4. `simq` CLI alias (`simq submit` → `daleq submit --plugin ios`, same flags and exit codes) and the merged
   skill, then retire simq's broker and workers.

## Phase 4 — multi-machine queue

One queue across the Mac, a Linux box and a Windows PC, connected over Tailscale/WireGuard. A job runs where
its requirements fit: iOS on the Mac, Android/QEMU on Linux, Windows builds on the PC.

**Roles**
- **Coordinator** (one per cluster): owns the queue, scheduling, cluster-wide locks, job records, logs and
  results. You choose it during setup and can move it later.
- **Node** (every machine, the coordinator included): advertises what it has and runs the jobs it is given. It
  runs them under local supervisors, exactly as today, so a node or network blip never kills a running job.
- **Clients** (MCP, CLI, hook) always talk to the local daleq. It forwards to the coordinator, so agents need
  no cluster knowledge.

**Setup**
```
daleq cluster init                      # on the machine you pick as coordinator: prints a join command + token
daleq cluster join <addr> <token>       # on each other machine
daleq cluster status                    # nodes, capabilities, pools, health
daleq cluster move-coordinator <node>   # hand the coordinator role to another machine
```
- `cluster.json` in each daleq home holds the coordinator address, this node's id and token, and the
  cluster's CA fingerprint.
- Without a cluster, daleq stays the single-machine daemon it is now.

**Moving the coordinator**
1. The old coordinator stops scheduling, puts queued jobs and pools in a state snapshot, and streams it to the
   target.
2. The target starts coordinating.
3. Every node is told the new address (and `cluster.json` is rewritten on each). Nodes reconnect and
   re-report their running leases.
4. Running jobs keep running throughout.
5. If the old coordinator is gone for good, run `daleq cluster move-coordinator <node> --force` on the target.
   It rebuilds state from the nodes' reports plus the last snapshot each node received.

**Transport and auth**
- HTTPS (HTTP/2) between daleq processes, over the tailnet.
- `cluster init` creates a small CA. Joining exchanges the one-time token for a node certificate (mTLS).
- The local unix socket stays for clients on the same machine.

**Nodes and placement**
- A node registers: os/arch, CPU budget, IO slots, its plugins' pools (`sim/1..N`), tags, tool versions (Xcode
  build, Android SDK) and the repos it can check out.
- Jobs may declare `os`, `arch`, `tags`, `node` and `resources`. Plugins add their own requirements: iOS needs
  darwin + `sim`.
- The scheduler matches requirements; among the nodes that fit, it prefers the submitting node, then the least
  loaded. CPU budgets, IO slots and pools are per node.
- Locks get a scope: `node` (default; `node_modules` on that machine) or `cluster` (e.g. a deploy, a shared
  account).

**Leases (as simq)**
- A node pulls work and holds a lease for each running job, renewed by heartbeat.
- Heartbeats carry state, phase, last output time and log offset.
- When a lease lapses (node gone), the job becomes orphaned on that node. It is re-queued elsewhere only if it
  is marked idempotent (plugin jobs: if the plugin says so, e.g. tests). Shell jobs are re-queued only with
  `retry: true`.
- When the node comes back, it reports the outcome. A report for a lease it no longer holds is kept as
  information and does not change the job.

**Code on another machine: snapshot**
- At submit, the client records the repo remote, HEAD sha and a patch of the dirty tree. Untracked,
  non-ignored files are included. The patch is built in a temporary index, so the submitter's repository is
  never touched (simq's snapshot design).
- The node applies them in its own checkout per repo (`git clone --shared` cache, worktree per job) and runs
  there. The job's cwd maps to the same relative path.
- Jobs submitted with `--here` (or cwd outside git) can only run on the submitting node.
- Idempotency already keys on the source fingerprint, so a resubmit from another machine with the same tree
  attaches.

**Output**
- Logs stream to the coordinator in chunks by offset. A node keeps its local copy until the coordinator
  acknowledges it.
- `daleq logs`, `wait` and `status` work from any machine.
- Artifacts (xcresult, screenshots, APKs) stay on the node by default and are listed in the result with a
  `daleq fetch <job> <artifact>` path. With `upload: true`, the coordinator stores them.

**Windows**
- Done: Job Objects for tree-kill (phase 1, item 2), with process and supervisor tests that run on a real
  Windows PC.
- Still needed before Windows can be a node: a PowerShell shell option next to `cmd`, the daemon/socket tests
  ported to Windows, and a CI runner (today they are run by hand over WSL interop).

**Build order**
1. Node registration + leases on one machine (coordinator and node in one process, over the same protocol).
2. A second node over the tailnet: placement, log streaming, cluster locks.
3. Snapshot checkouts.
4. `move-coordinator`, then `--force` recovery.
5. Windows node.

## Phase 5 — Android plugin

- `avd` pool cloned from a golden AVD/snapshot. Boot with `-no-window -no-snapshot-save` and a bounded
  `adb wait-for-device` + `sys.boot_completed` poll.
- `Heal`: cold boot → wipe data → recreate from golden.
- Jobs: Gradle `connectedAndroidTest` / `am instrument`, with JUnit XML parsed into the normalised result. The
  Gradle daemon and build cache are shared under an exclusive build lock per project.

## Phase 6 — QEMU plugin

- `vm` pool from base images, with a qcow2 overlay per job. `Heal` = discard the overlay.
- The serial console is the progress stream, and boot readiness uses `ready_on`. Commands go over SSH or the
  guest agent.
- Networking: user-mode with port forwards per slot.
