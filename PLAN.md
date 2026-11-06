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

Also done (ported from a parallel pools implementation, c7ced2a):
- a failed heal is retried after 30 s × failures (`Request.NotBefore` on the heal job)
- broken slots don't count as usable: a submit that needs more is refused, and a queued job fails with the reason
  instead of waiting forever
- `daleq pools reset POOL/SLOT` (index or id) heals a slot again, e.g. a broken one after a fix; doctor names it
- commands that lease slots get their ids in `DALEQ_SLOT_<POOL>`; plugins may name slots (`PoolSpec.IDs`)
- the `shell` plugin: pools from config.json (`plugins.shell`: slot ids plus a heal shell command) for devices
  without a plugin of their own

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

One queue across machines connected over Tailscale/WireGuard: from one laptop plus a Linux box up to a team's
fleet. A job runs where its requirements fit: iOS on a Mac, Android/QEMU on Linux, Windows builds on a PC.

**Focus.** daleq is published for setups we will never see, so the protocol and data model are designed for all
of the ideas in [IDEAS.md](IDEAS.md), while the first release ships only the simple policies below. Where daleq
competes is agent-first work (MCP, surviving agent cooldowns, attach on resubmit), device pools agents can
lease, and jobs that survive network blips. It does not try to out-schedule Nomad, Buildkite or self-hosted
GitHub runners.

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

**Capabilities**
- daleq ships a **capability catalog** (plugins add entries). Each entry has a detect command (present +
  version), platform and hardware constraints, and `requires` on other capabilities. The catalog is where the
  gotchas live, written by hand and never decided at scheduling time: `xcode` is darwin only, `ios-sim` needs
  `xcode`, `directx` is windows only, `cuda` needs an NVIDIA GPU, an x86 Android emulator on ARM is slow.
- A node runs every detect command at start and periodically (toolchains drift: Xcode updates itself) and
  reports its capabilities with versions, plus os/arch, CPU budget, memory, IO slots, its plugins' pools
  (`sim/1..N`), tags and the repos it can check out.
- daleq never installs anything. A missing capability is something the user installs; the catalog only makes
  the error precise.

**Placement**
- Jobs may declare `os`, `arch`, `tags`, `node`, capabilities with versions (`go>=1.23`) and `resources` (CPU,
  memory, IO, pools). Plugins add their own requirements: iOS needs darwin + `ios-sim` + the `sim` pool. Memory
  is admission accounting on every OS (no overbooking); only Linux could enforce it.
- Among the nodes that fit, the scheduler picks the least loaded. There is no preference for the submitting
  node: it overloads the machine the agent happens to run on. CPU budgets, IO slots, memory and pools are per
  node; a job never spans nodes.
- Placement is a scoring function over the nodes that fit, so later signals (data locality, warm caches, ETAs:
  see IDEAS.md) add terms without touching the protocol.
- A job no node fits is told why, and which of these it is:
  - **impossible in this cluster**: no node can ever have it (`xcode` and no darwin node). It fails at once.
  - **needs an install**: a node could have it (`go` missing on a Linux node). It fails at once and names the
    nodes and the capability, so the user installs it and resubmits.
  - **busy**: a node has it and is full. It waits.
- Locks get a scope: `node` (default; `node_modules` on that machine) or `cluster` (e.g. a deploy, a shared
  account).

**Pipelines: inputs, outputs and `after`**
- A job may declare **outputs** (paths in its workspace) and **inputs** (another job's outputs, by job id and
  name). Outputs are stored as content-addressed blobs (sha256) on the coordinator once the job succeeds.
- `after: <job>` holds a job in the queue until that job succeeds; if it fails or is cancelled, the waiting job
  is cancelled with the reason. Its inputs are fetched into its workspace before it starts, on whatever node it
  is placed on.
- So an agent submits a whole chain at once (download → design → iOS build) and it keeps moving while the agent
  sleeps. An agent that wants to look between stages simply submits the next one later.
- The repo snapshot (below) is the first kind of blob input; artifacts are outputs.

**Agent-held pool leases** ✅
- An agent can lease a pool slot for itself (`daleq lease sim`), not only through a job: interactive work such
  as screenshots and poking at the UI is session-length, not one command.
- The lease is renewed by the agent's calls (short TTL), has a maximum hold time, and lapses when the agent goes
  quiet: a compacted, cooled-down or crashed session must not keep a scarce device. Queued jobs can reclaim a
  lease that has been idle past its TTL.
- Metered per lease: time held, time active, holder session; shown by `daleq pools` and doctor.
- Release (or lapse) marks the slot dirty, so the existing heal runs before reuse.
- Same machine only: the agent drives the device directly. Remote proxying is in IDEAS.md.
- Independent of the cluster work; useful on one Mac today.
- Done (`internal/server/leases.go`): ops `lease`, `lease_renew`, `lease_release`, `leases`, and a `leases` field
  that renews on any request. The lease lives on its slot in `pools.json` (busy, no job), with the last 5 ended
  leases per pool. Config caps and defaults: `lease_ttl_sec` 120 (quiet this long: reclaimable by a queued job
  that needs the pool), `lease_lapse_sec` 900 (quiet this long: ends), `lease_max_sec` 7200. A lease does not
  take a slot a starving job is gathering. CLI `daleq lease POOL` / `lease renew` / `leases` / `release`
  (`DALEQ_LEASE` renews on any call; exit 75 when busy); MCP `daleq_lease` / `daleq_release`, where every tool
  call renews and the session's end releases.

**Job history**
- Every finished job keeps: node, queue wait, duration, and which caches it found warm. A few fields, recorded
  from the start, so the estimates in IDEAS.md have data the day they are built.

**Leases (as simq)**
- A node pulls work and holds a lease for each running job, renewed by heartbeat.
- Heartbeats carry state, phase, last output time, log offset and progress counts when the job reports them
  (plugins: tests done/total, targets compiled/total). Real counts, not guessed percentages; they are shown by
  `status` and `wait`. ✅ Progress counts: `plugin.Env.Progress(label, done, total)` (total 0 = unknown; a new
  phase clears it), fed live by `ExecOptions.OnLine`; the supervisor writes it into `status.json`, the node sync
  carries it, `model.View.Progress` exposes it to `status`/`wait`, the MCP summaries and `top`. The iOS plugin
  counts targets reached out of the build's dependency graph and finished tests (distinct, so retries count
  once). Tests have no total yet: xcodebuild prints none up front; the enumeration that sharding needs will
  supply it.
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
  `daleq fetch <job> <artifact>` path. With `upload: true`, or when they are declared outputs, the coordinator
  stores them as blobs.

**Windows**
- Done: Job Objects for tree-kill (phase 1, item 2), with process and supervisor tests that run on a real
  Windows PC.
- Still needed before Windows can be a node: a PowerShell shell option next to `cmd`, the daemon/socket tests
  ported to Windows, and a CI runner (today they are run by hand over WSL interop).

**Build order**
1. ✅ Node registration + leases on one machine (coordinator and node in one process, over the same protocol).
   `internal/server/node.go`: `Sync` (`node_sync` op) carries the node's info and reports (launch results,
   supervisor status, orphaned) and answers with start orders, cancels and the jobs it holds; every sync renews the
   lease (`lease_sec`, wall clock; the in-process node never expires). Jobs record their `node`. The daemon runs a
   local `NodeAgent` in-process; `no_local_node` + `daleq node` run it as a separate process over the socket;
   `daleq nodes` lists nodes. Placement is trivial (the local node, else the first live one); budgets and pools
   are still the coordinator's config. Tested in-process, over the socket, and as two processes (kill the node:
   its job is orphaned when the lease lapses; restart it: it rejoins).
2. ✅ A second node over the network (branch `phase4-step2`). Nodes with their own home ship output by offset
   (the coordinator keeps a capped mirror; dropped ranges are skipped so offsets match) and results with the
   outcome. `cluster init/join/token/status/remove/leave/backup-ca`: a stdlib-only ECDSA CA, join tokens over TLS
   pinned to the CA fingerprint, then mutual TLS 1.3 on `POST /v1/rpc` (same Request/Response as the socket). A
   joined machine's clients talk to the coordinator; the submit's cwd check, Prepare and fingerprint run on the
   submitting machine. `internal/capability`: a hand-written catalog with detection and versioned needs.
   Placement per node (static fit, dynamic fit, least loaded), fail-fast reasons (impossible / needs install /
   files elsewhere), waiting reasons, per-node budgets/IO/memory/pools (`name@node`), lock scopes. Tested in
   process, as two homes over HTTPS, and across a Mac coordinator and a Linux node on the WSL box over the LAN.
   Not yet: log streaming is by sync (fine for LAN; a stream would cut latency), job history fields beyond what
   job.json already holds.
3. ✅ Snapshot checkouts (branch `phase4-step3`). `internal/blob` (content-addressed store, HTTPS HEAD/GET/PUT
   checked against the hash), `internal/snapshot` (Take: commit + bundle of commits not on the remote + binary
   patch of the work tree incl. untracked, through a temporary index; Checkout: bare repo cache per source, fetch
   only what is missing, detached worktree per job, patch applied). Nodes check out beside the sync loop
   ("checking out"), jobs on their own machine run in place, `--here` pins. Tested in process (a job whose
   files are on "another machine") and from the Mac repo to the Linux node on the WSL box, unpushed commits and
   an uncommitted merge included.
4. ✅ Pipelines (branch `phase4-step4`): `outputs`/`inputs`/`after`, refs resolved at submit, downstream waits or
   is cancelled with the reason, nodes pack outputs into blobs beside the sync loop and unpack inputs before
   launch (`internal/pack`, escape-safe), `daleq fetch` / MCP `daleq_fetch`. Tested in process (a three-stage
   chain through an own-home node; failure and missing-output cancellation) and across machines (stage A on the
   Mac, stage B on the Linux node with A's output, B's output fetched back on the Mac).
5. ✅ `move-coordinator`, then `--force` recovery (branch `phase4-step5`). Full state snapshot handed over in the
   sync answer (Promote), redirects, the old coordinator becomes a node with a CA-signed certificate, `serve` as an
   in-process role loop, node inventory and adoption, re-reported outcomes, rekeyed pools; periodic state snapshot
   and peers on every node, `--force --ca-key`, failover search among peers. Tested in process and with real
   processes: two Mac homes and the Linux node on the WSL box, the role moved while 25 s jobs ran on the old
   coordinator's node and on Linux (both finished under the new one); and the coordinator killed for good while a
   40 s Linux job ran, mac2 taking over with --force (the job finished under it).
6. ✅ Windows node (branch `phase4-step6`): process start times, Task Scheduler service, Kill fallback for
   restarts, GUI-free detection (DirectX by DLL, Visual Studio via vswhere, Windows PowerShell), `--shell`, portable
   test packages run on real Windows. Found and fixed with a three-OS cluster (Mac coordinator, WSL Linux node,
   Windows node on the same box): interactive git credential prompts on nodes (now never; small repos carry their
   history), a Windows-only unpack escape, placement missing from the idempotency key, Windows cwds refused by a
   macOS coordinator, WSL and Windows taken for one machine.
7. ✅ Access tracking: locally detected `ssh-key`, `gh-auth`, `codesign`, `ios-profiles` capabilities; per-remote git
   access learned from checkouts steers big-repo snapshots; credentials stripped from remote URLs. Network probes
   (cloud logins, deploy targets) are in IDEAS.md.

Independent of the order above: agent-held pool leases, and progress counts in heartbeats (✅).

**Status panel (`daleq top`)** ✅ first cut: a zero-dependency live panel over the existing `list`, `pools` and
`nodes` ops (nodes with CPU/IO use, running jobs with phase, slots and quiet time, the queue, pool health, recent
outcomes; `--once` for one frame). It grows with the plan: progress counts (✅, a column that appears when a running job reports them), the unfit reason of queued jobs
(busy / needs install / after), agent leases and pipeline links become columns as they land. Later, keys to
filter and to follow a job's log.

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
