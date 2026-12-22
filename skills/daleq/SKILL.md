---
name: daleq
description: Run long or waiting shell commands (builds, test suites, installs, downloads, dev servers, polling until something is up, anything that may take over a minute) through daleq instead of Bash, so you never hang on a process and the result survives a cooldown. Use whenever a command could run long, never end, or needs waiting on.
---

# Running long commands through daleq

daleq is a local daemon on this machine. You hand it a command, get a job id back at once, and read the state,
output and result whenever you like. It kills hung commands (no output for 10 min by default), enforces a wall
clock, and keeps every job's output and outcome on disk, so a rate-limit pause or a new session loses nothing.

**Do not** run these directly in Bash: anything that may take more than a minute, never ends on its own (dev
servers, watchers, `tail -f`), or waits for something (`sleep`, `while/until` loops, `gh run watch`). Do not use
Bash `run_in_background` for them either. A hook turns most of these away (in Bash and PowerShell) and points here.
A plain dev server or watcher command (`npm run dev`, `vite`, `tsc --watch`) it may instead start as a daleq job
for you (the user may be asked first): the result then begins with the job's id and state, and a note next to it
says so. Follow that job with `daleq logs ID` or `daleq wait ID --until-ready`, and `daleq cancel ID` when you are
done with it.

## With the MCP tools (preferred)

1. `daleq_submit {"cmd": "...", "cwd": "<absolute path of your checkout>", "kind": "cpu"|"io", ...}` →
   `{id, state, cwd, ...}` immediately. **Always pass `cwd`**: without it the job runs where the daleq MCP server
   started, which in a worktree is another tree. Check `cwd` in the result. Add `"wait_sec": 60` to wait inline
   for short jobs. An argument the tool does not know is an error listing the valid names: fix the name, don't drop
   it.
2. `daleq_wait {"ref": id, "max_seconds": 120}` → returns when done, or after at most 120s with the current state.
   While `state` is `queued` or `running`, do other work or call it again. Never loop faster than that.
3. Done: `exit_code`, `finished_at`, `kill_reason` and the last 30 lines (`tail`, each line cut at 500 bytes,
   8 KiB in all) are in the result. A failed job also has `highlights`: up to 10 of the first failure lines above
   the tail (`--- FAIL`, `panic:`, `WARNING: DATA RACE`, `error:`, then `file.go:12:3:`; compiler warnings and
   notes are left out), each as `OFFSET: line`.
   `daleq_logs {"ref": id, "tail_lines": 200}` or `{"offset": N}` (continue from `next_offset`) for more.
   `{"grep": "FAIL|panic|error:"}` returns only the matching lines, each as `OFFSET: line`, to find a failure
   far above the tail; then read around it with `{"offset": OFFSET}`, or add `"context": 5` to get the 5 lines
   before and after each match in the same call (`OFFSET- line`; `--` between groups; `context_before` and
   `context_after` for one side only).
   `{"since": "2m"}` reads only what was written in the last 2 minutes; `since`/`until` also take `"+90s"`
   (after the job started), `"12:03"` and RFC 3339 times, and combine with `tail_lines`, `offset` and `grep`.
   The result's `window` shows the times it used. A job run by an older daleq has no times and says so: read it
   by offset or grep.
4. `daleq_cancel {"ref": id}` stops the whole process tree.

**Job events come to you.** With the daleq plugin, a monitor (`daleq watch`) runs beside the session and tells
you when a job you are not waiting for ends or becomes ready (`ready_on` matched, or a ready probe passed). A line
like this arrives on its own while you work:

    daleq job 20261119-101502-ab12 (unit tests) failed (exit 1, 42s). Check daleq_status 20261119-101502-ab12.

So after `daleq_submit` you can go on with other work instead of calling `daleq_wait` again and again; when the
line comes, read the result with `daleq_status` (and `daleq_logs`). Give each job a `label`: the line names it by
that. No line comes for a result a wait call already gave you, nor for anything from before the session started.
A line can be about a job another session, or the user, started in this checkout: leave those alone.
`daleq_wait` is the fallback and always works. The monitor is not there in `claude -p` runs, without the plugin, or
where Claude Code has no Monitor tool; lines can be late or dropped, and after `/clear` you may get none for jobs
running outside this checkout. When you need a result to go on and no line has come, call `daleq_wait`.

States: `queued`, `running`, `ready` (ready_on matched or a ready probe passed, still running; `ready_by` says which), `succeeded`, `failed`, `timed_out`,
`idle_killed` (no output for idle_timeout), `cancelled`, `orphaned` (its supervisor died, or its node stayed out of reach; rerun).
A running job whose status says `node NAME is not reporting` is not lost yet: wait, do not rerun it.

Pipelines run with pipefail: `cmd | tail -30` fails when `cmd` does. You rarely need the pipe: the result has
the last 30 lines and `daleq_logs` (with `grep`) reads the rest. Avoid `| head` and `| grep -q`: a reader that
quits early kills the writer (exit 141). Don't redirect output to a file (`> out.log 2>&1`): daleq then sees
nothing, the idle watchdog kills the job after 10 minutes of silence, and the log is empty. A `warning` on a succeeded job means its output looks like a failure.

Repositories with nested checkouts (agent worktrees under `.claude/worktrees/`) catch tools that walk the tree:
`gofmt -l .`, `grep -r`, `find .`, `prettier .` report the other checkouts' files too. Go's `./...` skips
dot-directories, so `go vet ./...` and `go test ./...` are fine. Use `gofmt -l $(git ls-files '*.go')` or the
tool's ignore option.

## Choosing options

| situation | options |
| --- | --- |
| build / test suite | `kind: cpu`; `weight` = the number of cores it should use (the build tool is told: `CARGO_BUILD_JOBS`, `MAKEFLAGS`, `DALEQ_CPUS`), e.g. a third of the machine for a heavy build so three can run; 1 for lint/unit tests |
| download, install, API polling | `kind: io` |
| dev server, emulator, anything you use while it runs | `kind: io`, `ready_on: "listening on|ready in"`, then `daleq_wait` with `until_ready: true`; `daleq_cancel` when done. Without `timeout_sec` it runs until it is not needed (daleq asks after an hour, below); with one (up to `timeout_sec: 21600`) the wall clock stops it even when ready. `stops_at` in the result says when |
| server that logs nothing reliable, or logs "listening" before it answers | a ready probe instead of, or beside, `ready_on` (the first to pass counts; `ready_by` in the result names it): `ready_http: "http://localhost:3000/health"` (2xx/3xx), `ready_tcp: "localhost:5432"`, or `ready_cmd: "pg_isready -q"` (exit 0; same shell, cwd and env as `cmd`). HTTP and TCP probes reach only this machine; for another host use `ready_cmd` |
| fail fast on a known fatal line | `fail_on: "FATAL|npm ERR!|error: linker"` |
| long build or suite (over 30 min) | `timeout_sec` up to 21600; a larger value is lowered to that (`adjusted` in the result says so) |
| legitimately silent for long (big link step, model download without progress) | `idle_timeout_sec: 1800` (0 = off) |
| two jobs must not touch the same thing at once | `locks: [{"name": "repo/node_modules"}]` (`mode: shared` for readers) |
| urgent | `priority: 10` (waiting jobs gain priority over time anyway) |

## Holding a device (simulator, phone) for hands-on work

For screenshots or driving a UI yourself, `daleq_lease {"pool": "sim", "note": "what for"}` gives you a slot:
`slot_id` names the device to drive directly (for `sim`: the simulator `daleq-N`; `xcrun simctl list devices |
grep daleq-N` gives its UDID). Every daleq tool call renews the lease, or
`daleq_lease {"renew": id}` without doing anything else. If you go quiet for 2 minutes a queued job may take it,
after 15 minutes it ends anyway, and it ends after 2 hours at most. `daleq_release {"lease": id}` as soon as you
are done; the device is reset before anyone else gets it. From the shell: `daleq lease sim`, `daleq lease renew ID`,
`daleq release ID`.

## Permissions

daleq is not a way around the user's rules. A submit whose command matches one of the user's Claude Code
`Bash(…)` deny rules is refused (`refused: … matches the Claude Code permission rule deny Bash(…)`; CLI exit 64).
Do not rephrase, wrap in a script or move the command elsewhere to get past it: tell the user what you wanted to
run and why, and let them decide. Judge a command you submit to daleq exactly as you would one you run in Bash.

## After a cooldown or in a new session

Resubmit the same command: if it is still running, or succeeded and the source tree is unchanged, daleq attaches
to that job (`"attached": true`) instead of running it again. A running job is attached to even when you changed
the source since it started; then `next` says the run does not test your changes: `daleq_cancel` it and submit
again when you need them tested. A `key` you choose applies within `cwd`: another repository or worktree with the
same key gets its own job. Or `daleq_list` and `daleq_status` by id. Pass
`force: true` to rerun a success on purpose. Failed jobs always rerun, and so do finished servers (`ready_on` or a ready probe)
and `io` jobs without outputs: only a running one is attached to. The fingerprint covers the git tree and the
files the command names, even gitignored ones; an input it can't see (read by a script, or under a directory you
named) needs `force`. From the shell, a reused result prints `REUSED: …`. When a submit runs the command again, the
result's `previous` names the last run and why it was not reused (`the source changed since`, a failure, …).

`reuse_on` (CLI `--reuse-on GLOB`, or `reuse_on` in a task) narrows the fingerprint to the files matching globs
relative to `cwd`, e.g. `["**/*.go", "go.mod", "go.sum"]`: a README edit or an unrelated commit then reuses the
result. Pass it only when you know every file the command reads; a fixture or config the globs miss gives a stale
result. A result's `reuse_on` (or `REUSED: … files matching …`) names the globs its key covered, also when the task
set them: if your change is outside them, the command did not test it, so submit with `force: true`. A glob that
matches no file falls back to the whole tree and `reuse_fallback` says why.

## Project settings

A `.daleq.toml` in the repository root sets `[env]` and `[defaults]` (`kind`, `weight`, `timeout`, `idle_timeout`) for
every job, so don't retype them: submit reports what it set (`project_env`, or `daleq: project env: …`). Your own
`env`, `kind` and so on win. When a command needs a tool path or variable every time, add it there (`{{main}}` is the
main checkout, `{{root}}` this one; machine-only values go in the gitignored `.daleq.local.toml`), never secrets.
The committed file cannot set variables that change which code runs (`PATH`, `LD_*`, `GIT_*`, `HOME`,
`*_OPTIONS`, `PYTHONPATH`, …): the submit fails naming the variable. Put the tool in its own variable and name it in
the command (`$TOOL_BIN …`), or pass the variable with the job's `env`; don't edit `.daleq.local.toml` to get
around it, that file is the user's. `project_env_overrides` lists project variables that replace one the job would
have inherited.

## Test guard

A project can turn on a guard in the same hook (`[guard] tests = true` in `.daleq.toml`). There you may add new
test files, and rework the ones your branch added, but not change, skip, move or delete the tests, snapshots and
golden files that were already there, and not lower coverage thresholds, with Edit, Write or a shell command. When
the guard blocks you: do not look for another way (a script, `sed -i`, a copy of the file, a special case in the
code so the test passes). If the existing test is wrong or contradicts the task, stop and tell the user which test,
what you would change and why. Only the user can put tests in scope, by starting the session with
`DALEQ_GUARD_TESTS=off`; do not set that variable, edit `[guard]` or Claude Code's settings to get past it.

## Keeping the machine awake

daleq keeps the machine from idle-sleeping while builds and tests are queued or running, on its own. Servers and
`io` jobs without outputs don't count: pass `keep_awake: true` if one must survive the user walking away, and
`keep_awake: false` for a long job that should not hold a laptop awake. It cannot stop a closed lid.

**Tasks.** When the project defines tasks (`daleq_tasks`, or `daleq tasks`), run them by name instead of guessing
the command: `daleq_submit {"task": "test", "task_args": "-run TestFoo"}`, or `daleq run test -- -run TestFoo`. A
task brings its own directory, timeout, weight, `fail_on`/`ready_on`/ready probes, env and needs. `[requires]` (e.g.
`go = ">=1.23"`) holds for every task and for commands that run that tool; a missing or too old tool fails the job at
once with what to install (`project_needs` names what it added). A success is reused only while the tools it ran with
keep their versions: after an upgrade, `previous` says `tools changed since: go 1.23.1 → 1.23.2`.

**Verify gate.** A project with `[verify] tasks = ["test"]` in `.daleq.toml` checks those tasks when you stop. If one
does not pass you are sent back with its job id and first failure lines (`daleq_logs` has the rest): fix the cause,
never the test, and finish again. A failed job stands while the tree is unchanged (with `reuse_on` in the task:
while the files matching its globs are); `daleq run NAME` runs it again.
`never run here` means run the task once yourself (`daleq run NAME`, or `daleq_submit {"task": NAME}`): the hook
only reruns what was run on purpose. If a task cannot pass for a reason outside your work (a missing tool or
secret, a failure that was there before), tell the user why and end your reply with the line
`daleq-verify: impossible TASK: REASON`. The user is shown it; it is not for a failure you caused. Do not turn
the gate off yourself (`[verify]`, `.daleq.local.toml`, `DALEQ_HOOK`): that is the user's decision.

## On Windows

daleq does not paper over cmd.exe and PowerShell; write commands for the shell that will run them.

- **The default shell is cmd.exe**, also when you call daleq from Claude Code's Bash tool (Git Bash). Bash syntax
  (`;`, `$VAR`, single quotes, `| tail`, `2>/dev/null`) breaks or means something else there. Either pass
  `"shell": "bash"` (`--shell bash`), which is Git Bash with pipefail, never WSL (`DALEQ_BASH` picks another
  bash.exe), or write cmd: `&`/`&&` between commands, `%VAR%`, double quotes only, `exit /b 3`, `>nul`.
  `"shell": "powershell"` (5.1) and `"pwsh"` (7) take PowerShell.
- **cmd has no pipefail**: `go test ./... | findstr FAIL` reports findstr's status. Drop the pipe (the result
  has the tail, `daleq_logs` has `grep`) or use `shell: bash`.
- **`notify` and pool `heal` commands always run under cmd.exe**: `%DALEQ_ID% %DALEQ_STATE%`, `%DALEQ_SLOT%`,
  not `$DALEQ_ID`. `notify: "claude"` needs no shell and works as on other systems.
- **Non-ASCII output from cmd built-ins (`echo`, `type`, `dir`) and Windows PowerShell 5.1 is lost** (`h?llo`):
  they write the console's OEM code page. Tools that write UTF-8 themselves (go, node, git, python) are fine.
  Use `shell: bash` or `pwsh`, or start a cmd command with `chcp 65001 >nul & `.
- **Stopping**: a timeout or cancel first sends CTRL_BREAK, then kills the whole tree 5 s later. Programs that
  handle CTRL_BREAK and carry on (`ping` prints its statistics) run up to those 5 s longer. A killed job's exit
  code is the shell's, not 137/143: 1 under cmd.exe, 3221225786 (0xC000013A) under `shell: bash`. Go by `state`
  and `kill_reason`, not the exit code.
- **Lines end in CRLF.** `fail_on`, `ready_on` and log `grep` match without the `\r`, so `ready$` works; raw
  output from `daleq_logs` still has it.
- **Paths are Windows paths**: the MCP `cwd` must be `C:\…`, not `/c/…` (from Git Bash, `cygpath -w "$PWD"` gives
  it). The CLI is fine either way: Git Bash converts `/c/…` arguments for it, and without `--cwd` it passes the
  current directory.
- **Calling `daleq.exe` from Windows PowerShell 5.1**: it does not escape `"` inside arguments, so
  `daleq submit -- 'Write-Output ("a")'` arrives broken. Use the MCP tools, or call daleq from Git Bash.

## Kept outputs, and servers without a timeout

- `outputs: ["build/app"]` on a submit keeps those paths or globs (relative to `cwd`) when the job succeeds. A
  later job takes them with `inputs: [{"job": id, "name": "build/app"}]` and waits for that job; `after: [id]` only
  orders. `daleq_fetch {"ref": id, "dest": "<absolute directory>"}` unpacks a finished job's outputs, wherever it
  ran.
- A `ready_on` or ready probe job submitted without `timeout_sec` runs until it is not needed: after an hour daleq asks you
  whether it is. Answer KEEP or STOP, or call `daleq_keep {"ref": id}`; 15 minutes after an unanswered question it
  is stopped.

## From the shell (no MCP)

Jobs run in the daemon's environment, not your shell's: `export X=1 && daleq submit -- script.sh` runs the
script without X. Pass what it needs with `--env X=1`, or `--pass-env X` (`--pass-env 'GODOT_*'` for a prefix);
submit prints a note naming exported variables the job won't get. `--ok-exit 77` makes exit 77 (a script's
"skipped") a success.

```bash
daleq submit --wait -q -- npm test       # foreground; hands back after 9 min max; -q = state + last lines
daleq submit --wait -qq -- make build    # -qq: the state line (+ the test summary, e.g. "total: 12") on success, the last lines on failure; --summary RE for your own
daleq wait ID                            # exit 6 = still running: run it again
daleq status ID --state                  # one word (running, succeeded, failed, …), exit code as wait
daleq logs ID --tail 100                 # --grep RE -C 3: matches with context; --since 2m: the last 2 minutes
daleq cancel ID
```

`daleq submit -- 'make test | tail'` (one argument) is a shell command. Several arguments (`-- grep "a b" f`)
reach the program as typed, quoted for the job's shell; under cmd.exe (the Windows default) an argument with
`"`, `%`, `!` or a line break is refused (exit 64): write the command as one cmd string, or add `--shell bash`.

Run these in the foreground with a 600000 ms Bash timeout: `--wait` hands back after 540 s at most. If your Bash
calls use a shorter timeout (a command that outlives it is moved to the background), wait less than that:
`--max-wait 110`, or `DALEQ_MAX_WAIT=110` in the environment. Exit codes: 0 succeeded, 1 failed, 3 timed out /
idle-killed, 4 orphaned or daemon unreachable, 5 cancelled, 6 still running (`daleq wait ID` again). A wait
rides out a daemon restart (an update): it reconnects for 30 s before giving up.

Never wait with a loop of your own (`until daleq status ID | grep …; do sleep 20; done`): `daleq status ID` also
prints the end of the job's output, where a grep finds "running" or "failed", and `daleq list` leaves out older
finished jobs, so such a loop can run for ever. `daleq wait ID` is the wait; if one call is too short,
`until daleq wait ID --max-wait 110; [ $? -ne 6 ]; do :; done` (without the test for 6 it spins for ever once the
job fails). A subagent that submits a job and
cannot wait for it hands the job id back to its parent instead.
