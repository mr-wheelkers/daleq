# Projects: `.daleq.toml`, tasks and the verify gate

## Project settings

A `.daleq.toml` at the root of a repository gives every job submitted there (CLI or MCP) the same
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

## Tasks

Name the commands a project runs, so agents and people stop retyping or guessing them:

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
`fail_on`, `ready_on`, `ready_http`, `ready_tcp`, `ready_cmd`, `needs`, `locks`, `resources` (pool slots, e.g. `["watch"]` or `["sim:2"]`), `outputs`, `reuse_on` (globs of the files its result depends on, e.g. `["**/*.go", "go.mod", "go.sum"]`; see Reuse on chosen files in [How it works](how-it-works.md)) and `[tasks.NAME.env]`. `.daleq.local.toml` can change a task for
one machine, which then keeps it on that machine. Nothing runs a task unless it is asked for by name, and the
submit prints the command it expanded to.

## Required tools

`[requires]` names tools of the capability catalog (git, go, python3, node, java, docker, xcode, …). It holds for
every task, and for any other command that runs one of those tools (`go test`, `cd web && npm test`, `python -m
pytest`), not for `git status` or a poll. A job whose tool is missing or too old fails at once with what to install,
or goes to a node of the [cluster](cluster.md) that has it. Versions are looked up in the job's own PATH, so a virtualenv's or
mise's python is the one checked. The versions a job ran with are kept with it, and a finished success is reused
only while they are unchanged: after `go` goes from 1.23.1 to 1.23.2, the same `go test` runs again and says why.
daleq checks tools; it never installs them (use mise, uv, asdf or nix for that).

## Verify gate

A project can keep an agent from saying "done" while its own tasks fail. Name the tasks:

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
