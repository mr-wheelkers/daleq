# daleq v1 issues

Issues and feature requests found while dogfooding daleq v1 (`main`, e49e416)
during Phase 4 development. One line per item.

Status: `fixed in <commit>` · `recorded in IDEAS.md / PLAN.md` · `won't fix (why)`.

| # | Item | Source | Status |
|---|------|--------|--------|
| 1 | `version`/`ping` can't tell builds apart (an old daemon looks like current main): add the VCS revision + dirty flag to `version`, `ping`, the daemon start log and `doctor`; doctor warns on a CLI/daemon build mismatch | Phase 4 session | fixed in aeea4a2 |
| 2 | `startLocked` (internal/server/daemon.go) leases pool slots before `pickNodeLocked`; when no node is available it returns false without releasing them, so the slots stay busy | Phase 4 session | fixed in phase 4 (scheduler rewrite on `phase4-step2`; not touched on v1 to avoid conflicts) |
| 3 | MCP tool results and `--json` HTML-escape `&&`, `<`, `>` (agents see `\u0026\u0026`) | inbox review | fixed in f90aed6 |
| 4 | `daleq_wait` on a running job shows no output, so agents call `daleq_logs` just to see progress: include the last 5 lines as `tail` | inbox review | fixed in f90aed6 |
| 5 | `daleq_submit` attaching to an earlier successful run only says `attached: true`; easy to mistake for a fresh result. `next` now says it is an earlier run, how old, and `force=true` | inbox review | fixed in f90aed6 |
| 6 | Finding a failure above the 30-line tail needs paging through `daleq_logs`: add `grep` (MCP) / `--grep` (CLI), matching lines as `OFFSET: line` | inbox review | fixed in 8c36a61 |
| 7 | MCP job summaries carry microsecond `submitted_at`/`started_at`/`finished_at` on every call: round to seconds, show `submitted_at` only while queued | inbox review | fixed in 701944e |
| 8 | Piped commands hide failures: `go test … \| tail -30` succeeded when go test failed (job 20261106-213100-fdd6). Now pipefail by default (opt-out `pipefail:false` / `--no-pipefail`), SIGPIPE (141) hint, `warning` on a success whose tail has a failure line, tool description updated | Phase 4 session | fixed in fb9464a |
| 9 | A failed job's tail is the end of a stack trace; the first failure (`--- FAIL`, `WARNING: DATA RACE`, `x_test.go:42:`) is above it. MCP results now have `highlights` (≤10 first failure lines above the tail, `OFFSET: line`) via daemon-side grep; supervisor-side caching recorded in IDEAS.md | Phase 4 session | fixed in 19fd1bf |
| 10 | A failed job with 0 bytes of output reads as just "failed, exit 1": `next` now says there was no output and to check the command and cwd | Phase 4 session | fixed in 19fd1bf |
| 11 | Resubmitting after an edit reruns (fingerprint changed) with nothing saying so: submit results now carry `previous: "ID (succeeded 4m ago; the source changed since)"` and the other reasons | Phase 4 session | fixed in ef25e59 |
| 12 | `gofmt -l .` (and grep -r, find) walk into nested `.claude/worktrees/*` checkouts. Not daleq's to fix (Go's `./...` already skips dot-dirs); skill now mentions it | Phase 4 session | documented in ef25e59 |
| 13 | Pipefail was off on Ubuntu (dash has no pipefail, so the probe fell back to plain sh): now falls back to `bash -o pipefail`; verified on Ubuntu 24.04 | Phase 4 session (WSL box) | fixed in 8a4b315 |

## v2 (main with the multi-machine queue)

| # | Item | Source | Status |
|---|------|--------|--------|
| 14 | `daleq submit -- echo -n hi` rejected `-n` as a daleq flag: flag.Parse swallowed the `--` and the command's args were parsed as flags | GodotPilot session | fixed in 9a35fdb |
| 15 | Several args after `--` were joined unquoted (`-- grep "a b" f` ran `grep a b f`): now shell-quoted as typed; one arg stays a shell command | inbox, while fixing 14 | fixed in 9a35fdb |
| 16 | `submit --wait` prints a long summary (cmd, absolute cwd, key, timestamps) on every call: `--quiet`/`-q` prints the state line and last lines only | GodotPilot session | fixed in 9a35fdb |
| 17 | Resubmitting a server (`ready_on`) or io poll/VM job attached to its old finished success (no VM started; stale `wait-ssh` result). Finished ones now always rerun; io jobs with `--output` and cpu jobs are still reused | GodotPilot session | fixed in 1813900 |
| 18 | `curl --progress-bar` writes one 28 KB `\r`-overwritten line, so the tail was unreadable: tails keep the text after the last `\r` | GodotPilot session | fixed in 1813900 |
| 19 | `daleq cancel` said "cancelling" while the process lived on ~1 s: cancel (CLI, MCP) now returns once it stopped, or says the signal was sent | GodotPilot session | fixed in 1813900 |
| 20 | Editing a gitignored input the command names (`replay .pilot/s05-altered.json`) still reused the old result: the fingerprint now hashes the files a command names as inputs (not redirect/`-o` targets or declared outputs) | GodotPilot session | fixed in 534a5fb |
| 21 | A reused result looked like a fresh one (`-q` showed only "ID succeeded"): submit prints `REUSED: … --force runs it again` on stdout | GodotPilot session | fixed in 534a5fb |
| 22 | Jobs couldn't be found by label (`daleq list \| grep` missed it): labels shown in full, `daleq list --label TEXT` | GodotPilot session | fixed in 534a5fb |
| 23 | `submit --wait` exited 4 "read response: EOF" when the daemon restarted for an update, though the job succeeded: waits now reconnect for 30 s and carry on | GodotPilot session | fixed in 728f12f |
| 24 | The default `--max-wait` 540 s outlasts agents' shorter Bash timeouts: `DALEQ_MAX_WAIT` (already supported) documented in the skill and README | GodotPilot session | documented in 728f12f |
| 25 | `export X=… && daleq submit -- script` ran without X, silently: `--pass-env NAME\|PREFIX*`, a submit note naming the shell's variables the job won't get (names only), skill gotcha first | GodotPilot session | fixed in 89a43f8 |
| 26 | A script's "skipped" exit 77 showed as `failed (exit 77)`: `--ok-exit 77` (MCP `ok_exit`) | GodotPilot session | fixed in 89a43f8 |
| 27 | A successful `submit -q --wait` still printed ~25 lines of build output: `-qq` prints only the state line on success (plus a warning if the output reads like a failure), the tail on failure; `-q` unchanged | GodotPilot session | fixed in 6696494 |
| 28 | A successful `dotnet test` under `-qq` gave no test counts, so a pass looked like "zero tests ran": `-qq` now echoes the last run of summary lines (MTP total/succeeded, VSTest, go `ok`, pytest, cargo, jest, vitest, gtest, ctest, mocha, rspec); `--summary RE` for others | GodotPilot session | fixed in d42e232 |
