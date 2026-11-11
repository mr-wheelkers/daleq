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
  local user cannot stand in for the daemon.
- `daleq stop`, and the install scripts through it, only stop a process they can tie to the daemon: the pid the
  daemon reports over its socket, or, from an older daemon, `daemon.pid` while the daemon lock is held and only if
  that process is older than the file. A stale pid left by a crash or a reboot is never signalled. A cluster coordinator listens on one TCP
  port, and every call to it uses mutual TLS with certificates from the cluster's own CA.
- It has no telemetry.

## Verifying a download

Releases are built by the repository's `build.yml` workflow, which publishes a `SHA256SUMS` file and a GitHub build
provenance attestation for each binary. `scripts/install-release.sh` (and so `/daleq-setup`) always checks the
checksum, which only catches a damaged download since the file comes from the same release; when `gh` is installed
and signed in it also runs `gh attestation verify --repo mr-wheelkers/daleq` and refuses a binary without a valid
attestation (v0.1.0 predates them). That ties the binary to daleq's CI and repository; it is not a review of the code.
To check by hand: `gh attestation verify <file> --repo mr-wheelkers/daleq`.

## daleq and Claude Code's permissions

A command an agent submits to daleq is an argument of an MCP tool call (`daleq_submit`), or the tail of a
`daleq submit -- …` Bash command. Either way it does not pass through Claude Code's check of Bash commands. What
that means, and what daleq does about it:

- **You approve daleq itself.** The plugin grants itself no permissions: Claude Code asks before each
  `daleq_submit` and shows the command, until you choose to always allow the tool. If you want to see every job
  before it runs, keep `mcp__daleq__daleq_submit` on "ask" (or out of your allow list).
- **Bash deny rules still hold.** Before a job is sent to the daemon, daleq reads Claude Code's settings (managed
  policy, `~/.claude/settings.json` and `settings.local.json` or `$CLAUDE_CONFIG_DIR`, and `.claude/settings.json`
  and `settings.local.json` in the job's directory, the submitter's directory and every directory above them) and
  refuses a job whose command or `notify` command matches a `Bash(…)` deny rule, part by part for compound
  commands (`cd x && rm -rf y` is caught by `Bash(rm:*)`). A settings file that exists but cannot be parsed refuses
  every job until it is fixed, rather than dropping its rules. There is no override in daleq: change the rule.
- **What is not covered.** Allow and ask rules (daleq cannot ask you anything mid-job; approving the daleq tool
  call is the ask), Claude Code's Bash sandbox (jobs run outside it, as your user), and rules for other tools.
  Matching is textual, as in Claude Code: a command hidden inside a script, `bash -c "…"` or a variable is not
  seen. Plugin jobs (`--plugin`) run the plugin's own commands and pool heal commands come from your config, so
  neither is checked.
- **Jobs outlive the session.** A job keeps running after the agent's turn or session ends, can wait on others
  (`--after`), and in a cluster can run on another machine you joined. `daleq list` and `daleq top` show what is
  running; `daleq cancel` stops a job's whole process tree.
