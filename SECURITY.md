# Security

daleq runs commands that agents hand it, on your machine and on machines you join into a cluster, so a flaw in it
can matter. Please report security issues privately, not in public issues: use **Report a vulnerability** on the
repository's Security tab (GitHub private vulnerability reporting). Include what you found, how to reproduce it, and
which version (`daleq version`) you ran.

Fixes go into the next release, and the report is credited unless you ask otherwise.

## What daleq does and does not do

- It runs only the commands its clients submit, as your user, with the daemon's environment plus what the submit
  passes. It never runs anything on its own, except the heal commands you configure for device pools.
- Its state (commands, environments, output) is stored in its home directory, readable only by your user. On Windows,
  where a new directory inherits its parent's access list, the daemon sets an explicit one on the home (your user
  and SYSTEM, protected from inheritance), and warns in `daemon.log` if it cannot.
- The daemon listens on a unix socket in its home, not on the network. When the home path is too long for one, the
  socket goes in a short per-user directory (`$XDG_RUNTIME_DIR/daleq` or `/tmp/daleq-<uid>`); the daemon and every
  client check that this directory is a real directory owned by you and closed to others before using it, so another
  local user cannot stand in for the daemon. A cluster coordinator listens on one TCP port, and every call to it
  except a join uses mutual TLS with certificates from the cluster's own CA (see [Clusters](#clusters)).
- `daleq stop`, and the install scripts through it, only stop a process they can tie to the daemon: the pid the
  daemon reports over its socket, or, from an older daemon, `daemon.pid` while the daemon lock is held and only if
  that process is older than the file. A stale pid left by a crash or a reboot is never signalled.
- With the plugin, `daleq watch` puts a line into the live Claude Code session when a job ends or becomes ready.
  The line names the job by its label, or the start of its command, and gives the watchdog's reason, which for
  `fail_on` quotes the output line that matched: text a job wrote reaches the agent without the agent asking for
  it. It is cut to one line of printable characters (label 60, reason 160). `DALEQ_WATCH=off` turns the lines off.
- It has no telemetry.

## Verifying a download

Releases are built by the repository's `build.yml` workflow, which publishes a `SHA256SUMS` file and a GitHub build
provenance attestation for each binary. `scripts/install-release.sh` (and so `/daleq-setup`) always checks the
checksum, which only catches a damaged download since the file comes from the same release; when `gh` is installed
and signed in it also runs `gh attestation verify --repo mr-wheelkers/daleq` and refuses a binary without a valid
attestation (v0.1.0 predates them). That ties the binary to daleq's CI and repository; it is not a review of the code.
To check by hand: `gh attestation verify <file> --repo mr-wheelkers/daleq`.

## Clusters

The machines of a cluster are one trust domain. Join only machines, and users on them, that you would let run
commands as you on every other member.

**Finding the coordinator.** A coordinator answers one question on the local network, by UDP on the cluster's port:
"who coordinates the cluster with this CA fingerprint?". It answers only a question that names its own CA, with its
port, node id and version, to the sender. That tells someone who already knows the fingerprint that the coordinator
is there, and nothing else. A node that asks trusts no answer: it connects over TLS and continues only with a
machine that holds a certificate of the cluster's CA. `"discovery": "off"` in `config.json` turns both off.

**Updates.** `daleq cluster update` makes the coordinator tell nodes to install a release, which is no more than
the coordinator can do anyway: it already runs commands on every node. The coordinator downloads the release's
binaries, checks them against the release's `SHA256SUMS` and, where `gh` is signed in, against their build
provenance, and hands them to the nodes over the cluster's mutual TLS. A node trusts its coordinator for the binary,
as it does for every job: it checks only that what arrived has the checksum it was told, and that it runs as the
version named. A node with `"updates": "off"` in its `config.json` ignores such orders.

**What any member can do.** A node certificate is accepted for every call over `/v1/rpc`, not only for its own
node's work. Any member (and anyone who can use daleq as its user on that machine) can submit jobs, which may run on
any node, the coordinator's machine included; cancel any job; and read any job's status and output, including its
command, directory and environment variables with their values. It can upload blobs to the coordinator and fetch
any blob whose sha256 it knows (job outputs and snapshots of source trees).

**What every member keeps.** Every few minutes the coordinator sends all nodes a state snapshot (for
`move-coordinator --force`), and each node keeps the latest one as `cluster/state.tgz`: every job's record
(command, directory, labels, outcome, and the *names* of its environment variables, never their values), the
device pools, the CA certificate, and the membership records (hashes of unused join tokens, certificate serials,
removed node names). It holds no log, no CA key and no private key. A removed node keeps the last snapshot it got
until `daleq cluster leave` deletes it.

**What daleq enforces.**

- A node's identity is the name in its certificate. A join token works exactly once, even when several joins race
  with it, and only for a node id the cluster does not have: not the coordinator's, not a member's, not a removed
  node's. `daleq cluster token --for NODE` is the one way to reuse an id; it revokes that id's earlier
  certificates when the node joins.
- `daleq cluster remove NODE` revokes every certificate the coordinator signed for NODE, by serial, and refuses
  the name, which also covers certificates issued before the coordinator kept serials (`members.json`).
- Only the target of `move-coordinator` can fetch the full state (it holds the CA key), and the coordinator
  deletes it from its blob store once the target has it.
- Job ids that come from the network must have daleq's own form (`20261110-215550-55d3`) before they name a
  directory, on the coordinator and on nodes.
- The coordinator's HTTPS port wants request headers within 10 s and cuts off request bodies that stall for a
  minute; join requests must arrive within 30 s, and each address gets 5 join attempts, then one more every 12 s;
  a blob upload is capped at `max_blob_mb` (4096). Nothing caps how much a member stores in total.

## daleq and Claude Code's permissions

A command an agent submits to daleq is an argument of an MCP tool call (`daleq_submit`), or the tail of a
`daleq submit -- …` Bash command. Either way it does not pass through Claude Code's check of Bash commands. What
that means, and what daleq does about it:

- **You approve daleq itself.** The plugin grants itself no permissions: Claude Code asks before each
  `daleq_submit` and shows the command, until you choose to always allow the tool. If you want to see every job
  before it runs, keep `mcp__daleq__daleq_submit` on "ask" (or out of your allow list).
- **The hook approves nothing new.** When the PreToolUse hook replaces a dev server command with its
  `daleq submit` ([Troubleshooting](docs/troubleshooting.md)), it tells Claude Code to run the replacement without a
  prompt only where a prompt would not have come: a Bash allow rule in managed policy, your `settings.json` or the
  project's `.claude/settings.json` or `settings.local.json` covers that exact `daleq submit` line (with
  `allowManagedPermissionRulesOnly`, only managed rules count), or the session runs with bypassPermissions.
  Everywhere else it tells Claude Code to ask you: the prompt shows the `daleq submit` and says that the hook
  rewrote the command (in dontAsk mode, where nobody is asked, the command is turned away instead). It does not
  replace a command that a Bash deny or ask rule matches, and the replacement holds the command only as plain
  words after `--`: a command with anything a shell could expand or split is turned away instead. Claude Code
  still checks its deny and ask rules against the replacement. This rests on Claude Code applying the hook's
  `updatedInput`; `DALEQ_HOOK=deny` makes the hook only ever turn commands away.
- **The test guard is a guard rail, not a boundary.** With `[guard] tests = true` the same hook turns away edits
  and shell commands that change the tests a branch started with ([Test guard](docs/test-guard.md)). It reads the
  tool call (the file path, the text of an Edit or Write, the command line) on this machine and keeps nothing. It
  judges what a call says, not what it does: a script, a program that writes files, or a command handed to daleq
  gets past it, and [docs/test-guard.md](docs/test-guard.md#what-it-does-not-catch) lists what else does. What holds is the order of trust: a repository can switch
  the guard on and never off, only `DALEQ_GUARD_TESTS=off` in the environment you start Claude Code with puts
  tests in scope, and the guard turns away the edits and commands that would set that switch. For a check that
  cannot be stepped around, run `scripts/check-test-integrity.sh` in CI. The guard comes before everything else
  the hook does: a command it turns away is never rewritten into a `daleq submit`.
- **Bash deny rules still hold.** Before a job is sent to the daemon, daleq reads Claude Code's settings (managed
  policy, `~/.claude/settings.json` and `settings.local.json` or `$CLAUDE_CONFIG_DIR`, and `.claude/settings.json`
  and `settings.local.json` in the job's directory, the submitter's directory and every directory above them) and
  refuses a job whose command, `notify` command or `ready_cmd` matches a `Bash(…)` deny rule, part by part for compound
  commands (`cd x && rm -rf y` is caught by `Bash(rm:*)`). A settings file that exists but cannot be parsed refuses
  every job until it is fixed, rather than dropping its rules. There is no override in daleq: change the rule.
- **What is not covered.** Allow and ask rules (daleq cannot ask you anything mid-job; approving the daleq tool
  call is the ask), Claude Code's Bash sandbox (jobs run outside it, as your user), and rules for other tools.
  Matching is textual, as in Claude Code: a command hidden inside a script, `bash -c "…"` or a variable is not
  seen. Plugin jobs (`--plugin`) run the plugin's own commands and pool heal commands come from your config, so
  neither is checked.
- **A repository's `.daleq.toml` cannot choose what runs.** The committed file sets environment variables for
  every job from that checkout, out of sight of your approval and the deny-rule check. So it may set ordinary
  variables and tool paths (`TOOL_BIN = "{{main}}/.tools/…"`, which a command then names), but not those that
  change which code runs: `PATH` and the other program-lookup variables, `LD_*` and `DYLD_*`, shell, git and
  editor hooks (`BASH_ENV`, all `GIT_*`, `PAGER`, …), configuration directories (`HOME`, `XDG_CONFIG_HOME`, …),
  and runtime options and load paths (`*_OPTIONS`, `*_OPTS`, `PYTHONPATH`, `DOTNET_STARTUP_HOOKS`, …; [docs/projects.md](docs/projects.md#project-settings)
  lists them all). Such a name stops the submit. `.daleq.local.toml`, read only from the main checkout and only
  while git does not track it, may set them: it is your file, as trusted as your shell profile, so anything that
  can write it (an agent with file access included) can change your jobs the same way. Submit names every
  variable the project set and which ones replace an inherited value (`project_env`, `project_env_overrides`).
- **`reuse_on` narrows a result's key in plain sight.** The committed file can narrow what a task's result is
  keyed on (`reuse_on`: only the files matching its globs), so a careless or hostile glob would pass off an old
  result as current. It can do so only for its own named tasks, never for other commands; every submit of such a
  task prints the globs, a reused result names them (`REUSED: … files matching …`, `reuse_on` over MCP), and
  `--reuse-on '**'` or `--force` overrides them.
- **Ready probes stay on the machine.** `ready_http` and `ready_tcp` make daleq itself open a connection, which
  no Bash rule sees. They may reach only the machine the job runs on (loopback; checked again on the address
  actually connected to), follow no redirect, use no proxy and send nothing but a GET. Only `ready_hosts` in your
  `config.json` (in a cluster, the coordinator's) widens that: not a job, not a repository's `.daleq.toml`.
  `ready_cmd` is a command like the job's own, and is held to your deny rules like it (above).
- **The verify gate starts nothing that nobody ran.** With `[verify]` in a `.daleq.toml`, the Stop hook checks
  the named tasks when Claude stops. It reruns a task only when the same command, directory and environment were
  run on purpose before (`daleq run`, `daleq_submit`), which went through your approval; otherwise it asks the
  agent to run it and starts nothing. It submits like every other client, so your deny rules and the variables a
  committed file may not set hold. What a committed `[verify]` gains is that it can send an agent back to work,
  at most three times in a row, and every stop that goes through unverified is shown to you. As with any task, a
  script the command names can change without the command changing, and a task's `reuse_on` decides which edits
  the gate looks at: one outside its globs is not verified.
- **Jobs outlive the session.** A job keeps running after the agent's turn or session ends, can wait on others
  (`--after`), and in a cluster can run on another machine you joined. `daleq list` and `daleq top` show what is
  running; `daleq cancel` stops a job's whole process tree.
