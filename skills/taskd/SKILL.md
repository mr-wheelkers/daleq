---
name: taskd
description: Run long or waiting shell commands (builds, test suites, installs, downloads, dev servers, polling until something is up, anything that may take over a minute) through taskd instead of Bash, so you never hang on a process and the result survives a cooldown. Use whenever a command could run long, never end, or needs waiting on.
---

# Running long commands through taskd

taskd is a local daemon on this machine. You hand it a command, get a job id back at once, and read the state,
output and result whenever you like. It kills hung commands (no output for 10 min by default), enforces a wall
clock, and keeps every job's output and outcome on disk, so a rate-limit pause or a new session loses nothing.

**Do not** run these directly in Bash: anything that may take more than a minute, never ends on its own (dev
servers, watchers, `tail -f`), or waits for something (`sleep`, `while/until` loops, `gh run watch`). Do not use
Bash `run_in_background` for them either. A hook turns most of these away and points here.

## With the MCP tools (preferred)

1. `taskd_submit {"cmd": "...", "kind": "cpu"|"io", ...}` → `{id, state, ...}` immediately.
   Add `"wait_sec": 60` to wait inline for short jobs.
2. `taskd_wait {"ref": id, "max_seconds": 120}` → returns when done, or after at most 120s with the current state.
   While `state` is `queued` or `running`, do other work or call it again. Never loop faster than that.
3. Done: `exit_code`, `finished_at`, `kill_reason` and the last 30 lines (`tail`) are in the result.
   `taskd_logs {"ref": id, "tail_lines": 200}` or `{"offset": N}` (continue from `next_offset`) for more.
4. `taskd_cancel {"ref": id}` stops the whole process tree.

States: `queued`, `running`, `ready` (ready_on matched, still running), `succeeded`, `failed`, `timed_out`,
`idle_killed` (no output for idle_timeout), `cancelled`, `orphaned` (its supervisor died; rerun).

## Choosing options

| situation | options |
| --- | --- |
| build / test suite | `kind: cpu`, `weight` 2–4 for heavy builds, 1 for lint/unit tests |
| download, install, API polling | `kind: io` |
| dev server, emulator, anything you use while it runs | `kind: io`, `ready_on: "listening on|ready in"`, then `taskd_wait` with `until_ready: true`; `taskd_cancel` when done |
| fail fast on a known fatal line | `fail_on: "FATAL|npm ERR!|error: linker"` |
| legitimately silent for long (big link step, model download without progress) | `idle_timeout_sec: 1800` (0 = off) |
| two jobs must not touch the same thing at once | `locks: [{"name": "repo/node_modules"}]` (`mode: shared` for readers) |
| the job needs a device from a pool (simulator, emulator, VM) | `resources: {"sim": 1}`; the slot id is in `$TASKD_SLOT_SIM` (`taskd pools` lists slots) |
| urgent | `priority: 10` (waiting jobs gain priority over time anyway) |

## After a cooldown or in a new session

Resubmit the same command: if it is still running, or succeeded and the source tree is unchanged, taskd attaches
to that job (`"attached": true`) instead of running it again. Or `taskd_list` and `taskd_status` by id. Pass
`force: true` to rerun a success on purpose. Failed jobs always rerun.

## From the shell (no MCP)

```bash
taskd submit --wait -- npm test          # foreground; hands back after 9 min max
taskd wait ID                            # exit 6 = still running: run it again
taskd logs ID --tail 100
taskd cancel ID
```

Run these in the foreground with a 600000 ms Bash timeout. Exit codes: 0 succeeded, 1 failed, 3 timed out /
idle-killed, 4 orphaned or daemon unreachable, 5 cancelled, 6 still running.
