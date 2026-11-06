# Plan

taskd is one Go codebase: a general core plus plugins for device-bound work (iOS simulators, Android emulators,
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

## Phase 1 — taskd core ✅ v0.1 (this repo)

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
- `taskd doctor`
- `taskd service install|uninstall|status`: launchd agent / systemd user unit running `serve --standby`, which
  waits for an on-demand daemon to exit and takes over (no restart loop); stopping it never touches jobs
  (`KillMode=process`, `AbandonProcessGroup`). The systemd side is unit-tested only so far.
- short private socket fallback (`/tmp/taskd-<uid>/<hash>.sock`) when the home path is too long for a unix socket
- output size cap per job (`max_log_mb`, default 200): head in `output.log`, rolling tail segments, logical offsets

Still open in phase 1, in order:
1. **Run it for real on the Mac** for a few days with the hook on, and tune the hook patterns and defaults.
   Check whether `notify: claude` (headless `claude --resume … -p`) behaves well while the interactive session is
   open. If it doesn't, switch the preset to a desktop notification.
2. **Windows Job Objects**: assign each command to a job object with KILL_ON_JOB_CLOSE, replacing `taskkill /T`.
   Then test on Windows. The socket already works there (AF_UNIX on Windows 10 1803+).

## Phase 2 — plugin protocol and resource pools

Progress:
- ✅ **Resource pools** in the core (`internal/pool`, scheduler, `pools.json`): slots `ready | busy | dirty | healing |
  broken`; `--resource sim[:N]` / MCP `resources`, leased alongside CPU/IO and locks, with the same starvation
  reservation; ids in `TASKD_SLOT_<POOL>`. Timed out, idle-killed, cancelled and orphaned runs leave their slots
  dirty; a plain failure (the command's own exit code) does not. Heals back off (30 s × failures) and three in a row
  mark a slot broken; a queued job that can no longer be served fails with the reason; `taskd pools reset` after a
  fix; `doctor` fails on broken slots. A daemon restart re-heals slots that were mid-heal or leased by a job that is
  gone.
- ✅ **`pool.Provider`** (`Provision`, `Heal`, `HealTimeout`, `Doctor`) and a `CommandProvider` for pools described
  in `config.json` (`slots` + a `heal` shell command), so pools are usable before any plugin exists.
- Open: job types and `Run(job, lease) → events`, `events.jsonl`, the normalised result, `Prune()`, and a registry
  for compiled-in plugins (today they would set `Daemon.Providers` between `New` and `Start`). These are best shaped
  by the iOS plugin in phase 3. Infrastructure failures inside a run can only dirty a slot once plugins report them
  as events.

Design:

- **A plugin** is a Go package compiled into `taskd`. One binary keeps install and versioning simple. It
  registers:
  - a name and the job types it runs (`ios.test`, `android.test`, `qemu.run`)
  - the resource pools it provides (`sim`, `avd`, `vm`)
  - a config schema
  - hooks: `Provision(pool)`, `Run(job, lease) → events`, `Heal(resource)`, `Doctor()`, `Prune()`
- **Resource pools.** Slots have a state: `ready | busy | dirty | broken`.
  - A job declares what it needs (`resources: {sim: 1}`), and the scheduler leases a slot alongside the
    CPU/IO budget and the locks.
  - A timeout, idle kill or infrastructure failure marks the slot `dirty`, and the plugin's `Heal` runs before
    the slot is reused.
  - Repeated heal failures mark it `broken`, and `doctor` warns.
- **Plugin runs go through the same supervisor.** The plugin's steps are commands with watchdogs, plus structured
  events (phase, progress, artifact, result) written to `events.jsonl` next to `output.log`. Idle detection
  counts events as activity.
- **Normalised result** fields: `status`, `exit_code`, `summary`, `failures[]` (id, message, attachments),
  `artifacts{}`, `timings{}`. MCP returns them, and the CLI prints them.

## Phase 3 — iOS plugin (port of simq to Go)

- **Port:**
  - fingerprint / build-skip stamps
  - `build-for-testing` into per-project DerivedData, with an exclusive build lock and shared test locks
    (taskd locks)
  - `test-without-building` from an APFS clone of the products
  - xcresult summary, failures, attachments
  - per-class durations and sharding (a parent job fans out child jobs)
  - snapshot checkouts
- **Simulators become the `sim` pool.** The golden simulator plus clones is `Provision`, and
  reboot → erase → reclone is `Heal`. Only `simq-*` devices are ever touched.
- **Compatibility:**
  - `.simq.toml` keeps working
  - `simq submit/wait/status/log/cancel` stays as a thin alias for `taskd submit --plugin ios`, with the same
    exit codes
  - the simq skill becomes part of the taskd plugin
- **Port the tests too:** the fake `xcodebuild`/`xcrun` shims and the FaultApp fixture. Develop on the Mac,
  since nothing here runs in the cloud.

## Phase 4 — Android plugin

- `avd` pool cloned from a golden AVD/snapshot. Boot with `-no-window -no-snapshot-save` and a bounded
  `adb wait-for-device` + `sys.boot_completed` poll.
- `Heal`: cold boot → wipe data → recreate from golden.
- Jobs: Gradle `connectedAndroidTest` / `am instrument`, with JUnit XML parsed into the normalised result. The
  Gradle daemon and build cache are shared under an exclusive build lock per project.

## Phase 5 — QEMU plugin

- `vm` pool from base images, with a qcow2 overlay per job. `Heal` = discard the overlay.
- The serial console is the progress stream, and boot readiness uses `ready_on`. Commands go over SSH or the
  guest agent.
- Networking: user-mode with port forwards per slot.
