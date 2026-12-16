# daleq

*Named in homage to the Daleks: it exterminates hung processes.*

**A job queue for coding agents, on one machine or a cluster of them. Heavy work and waiting get queues of their
own; every job gets a watchdog and a durable result, runs on a machine that can run it, and is never run twice on
the same tree.**

Coding agents hang on long commands. A build, a test suite or a dev server ties up the session, a rate-limit pause
or a crash loses the result, and a process that never ends blocks the agent for good. Several agents on one laptop
fight over its cores. And one machine is rarely enough: an app that ships on macOS, iOS, Windows and Linux has to be
built and tested on each of them.

daleq runs those commands for the agent. It hands back a job id at once, runs the command under watchdogs and keeps
every output and outcome on disk. Each machine has two queues:

- **Heavy jobs** (`cpu`: builds, test suites) share a budget of the machine's cores, so five agents do not start
  five builds on eight cores.
- **Waiting jobs** (`io`: dev servers, downloads, polling) take slots of their own and never hold back the heavy
  ones.

On one machine, that is all there is to it. Join your Macs, Linux boxes and Windows PCs into a cluster, and the same
queue spans them: each job goes to the least loaded machine that has what it needs, and they all run at once. One
agent, in one session, can build the iOS app on a Mac, the Windows installer on a PC and the server on a Linux box,
and read all three results the same way, even after a pause.

**Documentation: [mr-wheelkers.github.io/daleq](https://mr-wheelkers.github.io/daleq/docs/)** (the same pages are
in [docs/](docs/)).

## What it does

### Runs the commands an agent waits on

- **Watchdogs.** A wall-clock limit, a limit on silence (10 minutes without output means hung), a regex that fails
  a job early, and a regex or a probe (a URL, a port, a command) that marks a server ready. A kill takes the whole
  process tree.
- **Results that survive.** Output and outcome stay on disk for 7 days, past a rate-limit pause, a crash or the
  end of the session. The same command on an unchanged tree returns the earlier success instead of running again.
- **A hook that steers the agent.** Commands that never end or only wait (dev servers, `tail -f`, watch modes, long
  `sleep`s, polling loops) are turned away and the agent is pointed to daleq; a plain dev server command is started
  as a daleq job instead.
- **Job events.** With the Claude Code plugin, the agent hears when a job it is not waiting for ends or becomes
  ready, and gets on with other work meanwhile.

### One queue across your machines

Join a Mac, a Linux box and a Windows PC into one cluster, over a LAN, Tailscale or WireGuard. The agent submits
exactly as it does on one machine; the cluster decides where each job runs.

```bash
daleq cluster init --advertise mac.local          # on the Mac: prints a one-time join command
daleq cluster join mac.local:7787 TOKEN --ca FP   # on the PC and the Linux box

daleq submit --os windows --wait -- msbuild App.sln /p:Configuration=Release
daleq submit --needs xcode --wait -- xcodebuild test -scheme App
```

- **Your code travels with the job.** A job carries a snapshot of the work tree, uncommitted and untracked changes
  included, so the PC builds exactly what the agent sees on the Mac. Your repository, index and stash are never
  touched.
- **Placement by what each machine has.** Every node reports its OS, architecture, CPU, memory, tags and the tools
  it has with their versions (xcode, go, node, python3, java, docker, msbuild, pwsh, cuda, …), and what it can sign
  or reach (codesign, provisioning profiles, ssh keys, `gh` sign-in). A job names what it needs; the least loaded
  node that fits gets it.
- **Clear refusals.** A job no machine could ever run fails at once with the reason (`install go>=1.24 on
  linux-box (it has go 1.23.2)`), instead of waiting for ever.
- **Results from anywhere.** Logs, status and waits work from any machine of the cluster, and a pipeline can hand
  one job's files to the next across machines.
- **Its own security.** Mutual TLS with certificates from the cluster's own certificate authority, one-time join
  tokens, and a coordinator that can move to another machine while jobs keep running.

### Shares a machine, and its devices

- **One queue for every session and worktree**, with a CPU budget, priorities and named locks, so five agents do
  not start five builds on eight cores.
- **Device pools with leases.** iPhone, iPad and Apple Watch simulators, or devices of your own. A slot left in a
  bad state is healed before anyone reuses it.
- **Keeps a laptop awake** while a build or test suite is running, and lets it sleep when the work is done.

### Keeps the agent honest

- **Project tasks.** `daleq init` finds a project's build and test commands and names them in `.daleq.toml`, so
  agents run `daleq run test` instead of guessing.
- **Verify gate.** With `[verify] tasks = ["test"]`, Claude may not say it is done while one of those tasks fails.
- **Test guard.** Off until a project turns it on: the agent may add tests, but not edit, skip or delete the ones
  that were already there.

Works with Claude Code as a plugin (MCP server, hook, skill, job events monitor), and with any other agent through
the same MCP server and CLI. Runs on macOS, Linux and Windows.

## daleq or Claude Code's own background tasks

Claude Code runs commands in the background by itself: Bash with `run_in_background`, a foreground command that
moves to the background at its timeout, the Monitor tool, and `/tasks` to list and stop them. That needs no install
and is enough for a command that ends while you are in the session. daleq is for what it leaves out:

| | Claude Code's background tasks | daleq |
| --- | --- | --- |
| When Claude Code exits | Background tasks are cleaned up (they carry on if you background the session instead of exiting it) | The job runs on under its own supervisor; its output and outcome stay on disk for 7 days |
| A command that hangs | No check for silence. No time limit in a local session; unattended runs (`claude -p`, the Agent SDK, CI, cloud) stop a background command after 30 minutes by default, 10 in some `claude -p` runs | Killed after 10 minutes without output, and at a wall clock (30 minutes by default, 6 hours at most) |
| Failing early, a server being ready | Monitor passes each output line to Claude, which decides; a watch ends after 5 minutes by default, 30 at most | A regex ends the job as failed (`fail_on`) or marks it ready (`ready_on`), or a probe of a URL, a port or a command does (`ready_http`, `ready_tcp`, `ready_cmd`); no model is asked |
| The same command on an unchanged tree | Runs again | Returns the earlier success for 24 hours, with nothing declared: the key is the command plus a fingerprint of the git tree, or of the files a task names with `reuse_on` |
| Long commands in the foreground | Moved to the background at their timeout, unless they start with `sleep` | A hook reads the command as a shell would and turns away ones that never end or only wait, before they start; a plain dev server or watcher command it starts as a daleq job instead |
| Several sessions or worktrees | Each has its own tasks; the docs describe no shared queue or locks | One queue for the machine: a CPU budget, priorities and named locks |
| Other machines | Commands run where the session runs | One queue across macOS, Linux and Windows machines; a job goes to one that has what it needs, with your uncommitted changes |
| Simulators and other devices | Nothing | Pools with leases; a slot left in a bad state is healed before anyone reuses it |
| Hearing about output | Monitor pushes lines into the conversation as they arrive | With the plugin, a monitor (`daleq watch`) puts one line into the conversation when a job ends or becomes ready, not its output. Otherwise asked for: `daleq_wait` in steps of at most 120 s, or a `notify` command when the job ends |
| Permissions | They are Bash tool calls, under your permission rules and sandbox; Monitor follows the same Bash rules | Bash deny rules are honoured; allow and ask rules and the sandbox are not ([Permissions](docs/privacy.md#permissions)) |
| Agents | Claude Code | Any MCP client or shell ([docs/agents.md](docs/agents.md); only Claude Code is tested) |

The Claude Code column is from its [tools reference](https://code.claude.com/docs/en/tools-reference) and
[interactive mode](https://code.claude.com/docs/en/interactive-mode) pages as of 2026-11-19; it changes often.

**Prefer the native tools** when the command ends while the session is open and you are there to see it: a quick
build, a dev server for the next ten minutes, a log to watch. There is nothing to install, Monitor tells Claude
without being asked, and the command stays under your Bash permission rules and sandbox.

**Prefer daleq** when the result must outlive the session (a rate-limit pause, a crash, tomorrow's session), when a
command may hang without output, when the work needs more than one machine or OS, when several sessions or
worktrees share the machine's cores or one simulator, or when the same build and tests are asked for again and
again on an unchanged tree.

Both can be installed together. By default daleq's hook also takes dev servers, watch modes, followed logs and long
sleeps that Claude asks to run in the background: it turns them away, or starts a plain dev server command as a
daleq job itself. Add `# daleq:allow` to a command to run it natively, or set `DALEQ_HOOK=off`.

## Quick start

In Claude Code:

1. `/plugin marketplace add mr-wheelkers/daleq`
2. `/plugin install daleq@daleq`
3. `/daleq-setup`, which installs the `daleq` binary from the latest release after checking it. Then restart Claude
   Code.

Then, in a project's folder, `daleq init` names its build and test commands as tasks and sets the project up so
that everyone who opens it in Claude Code uses daleq. Other agents, installing without the plugin, updating and
uninstalling are in [Install](docs/install.md).

Ask the agent in plain words; the skill and the hook steer it to daleq:

- "Run the full test suite and tell me what failed." The agent submits it, waits in bounded steps, and reads the
  first failure lines daleq highlights, even above a long stack trace.
- "Start the dev server and check the home page loads." The agent submits it as a server that counts as ready when
  it prints `listening on`, checks the page, and cancels it when done.
- "Build the release, I'll be back in an hour." After the break, the same submit attaches to the finished job
  instead of building again, and its output is still there.
- "Build and test it on Windows too." With a Windows PC in the cluster, the agent submits the same commands with
  `--os windows`; your uncommitted changes go with them.

## Documentation

All of it is on [mr-wheelkers.github.io/daleq](https://mr-wheelkers.github.io/daleq/docs/), and in [docs/](docs/):

- [Install](docs/install.md): the plugin, the binary on its own, setting up a project, updating, uninstalling.
- [Use](docs/use.md): the MCP tools and the CLI, `config.json`, daleq's home, keeping the machine awake, `daleq
  top`.
- [Projects](docs/projects.md): `.daleq.toml`, tasks, required tools, the verify gate.
- [Several machines](docs/cluster.md): setting up a cluster, security, placement, snapshots, Windows nodes, moving
  the coordinator.
- [Pipelines](docs/pipelines.md): chains of jobs that hand their files on, across machines too.
- [Plugins](docs/plugins.md): simulator pools, pools of your own devices, holding a device yourself.
- [Job events](docs/job-events.md): what the agent hears about in a live session, and when.
- [Test guard](docs/test-guard.md): what it stops, who can switch it, what it misses, and the CI check.
- [Windows](docs/windows.md): shells, pipefail, encoding, stopping, paths, and the Claude desktop app.
- [Other agents](docs/agents.md): Codex CLI, Cursor, GitHub Copilot, Gemini CLI.
- [How it works](docs/how-it-works.md): daemon, supervisors and nodes, watchdogs, scheduling, reuse, exit codes.
- [Troubleshooting](docs/troubleshooting.md).
- [Privacy and permissions](docs/privacy.md), and [SECURITY.md](SECURITY.md) for what daleq trusts and why.
- [Versioning](docs/versioning.md): what a major, minor and patch release may change.
- [Develop](docs/develop.md): building, testing and the checks CI runs.

## Status

daleq runs its author's own multi-platform work, driven from one agent session, and grows with that use. macOS, Linux and
Windows are supported and tested (Windows on Windows 11). From 1.0.0 on, releases follow
[Semantic Versioning](docs/versioning.md). Clusters are the newest part and still experimental: their commands and
protocol may change between releases. Next: plugins for Android emulators and QEMU VMs, beside the iOS one. Designs
worth having but not built yet are in [IDEAS.md](IDEAS.md).

Report problems and ideas in [GitHub issues](https://github.com/mr-wheelkers/daleq/issues). Report security issues
privately, as described in [SECURITY.md](SECURITY.md).

## License

daleq was created by Sviatoslav Kolesnyk and is licensed under the [Apache License 2.0](LICENSE): free to use, change
and share. Copies and derived works must keep the [NOTICE](NOTICE) file and mark what they changed. The licence
covers the code, not the name: a fork should use a name of its own rather than "daleq".
