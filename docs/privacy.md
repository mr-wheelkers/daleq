# Privacy and permissions

## What it stores, and privacy

daleq keeps its state in its home: `~/Library/Application Support/daleq` (macOS), `$XDG_STATE_HOME/daleq` or
`~/.local/state/daleq` (Linux), `%USERPROFILE%\.daleq` (Windows), or `$DALEQ_HOME`. Each job's command, working
directory, environment variables passed to it, output and outcome are stored there, readable only by you (on
Windows the daemon gives its home an access list for you and SYSTEM only, rather than inheriting its parent's), and
pruned 7 days after the job finishes (`retain_days`). Jobs from other machines of a cluster check out and build in it too,
and are [cleaned up there](use.md#build-folders). daleq itself has no telemetry and makes no network
connections, except between machines you join into a [cluster](cluster.md) yourself (mutual TLS).

## Permissions

Commands sent through daleq are not checked by Claude Code's Bash permission rules or its Bash sandbox: to Claude
Code they are an argument of the `daleq_submit` tool. So:

- Claude Code asks before each `daleq_submit` (showing the command) until you always-allow the tool. The plugin
  never allows it for you. Keep it on "ask" if you want to approve every job.
- daleq refuses any job whose command or `notify` command matches one of your Claude Code `Bash(…)` **deny**
  rules (managed, user and project settings, compound commands checked part by part), before it reaches the
  daemon. Allow and ask rules, the sandbox and commands hidden in scripts are not covered.

Details in [SECURITY.md](../SECURITY.md#daleq-and-claude-codes-permissions).
