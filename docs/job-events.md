# Job events in the live session

With the plugin, Claude Code starts `daleq watch` as a [monitor](https://code.claude.com/docs/en/plugins/components#monitors)
in every interactive session. It prints one line when a job ends or becomes ready (its `ready_on` matched, or a
ready probe passed: the line says which, as in `ready: ready_tcp connected`), and Claude Code hands each line to
the agent as a notification. The agent can submit a job, go on with other work, and hear about it
without asking:

```text
daleq job 20261119-101502-ab12 (unit tests) failed (exit 1, 42s). Check daleq_status 20261119-101502-ab12.
daleq job 20261119-101731-0c4e (api) timed_out: timed out after 30m0s. Check daleq_status 20261119-101731-0c4e.
daleq job 20261119-102210-77a1 (dev server) ready: ready_on matched, still running. Check daleq_status 20261119-102210-77a1.
```

- **Whose jobs.** Jobs submitted with the session's id, and jobs submitted on this machine in the checkout the
  session works in: the nearest directory with a `.git` at or above its working directory, or, outside git,
  anything under that directory. A worktree nested in the checkout is a checkout of its own. Both rules are needed.
  Claude Code's documentation says a monitor starts in the session's working directory; it does not say whether
  the monitor gets the session's id, so `daleq watch` uses `CLAUDE_CODE_SESSION_ID` when it is set and does not
  count on it. And the id is not stable: after `/clear` Bash commands carry a new one, while the MCP server keeps
  the one it started with, and so does a running monitor. The price: two sessions in the same checkout hear about
  each other's jobs. Sessions in separate worktrees do not. `daleq watch --scope session` or `--scope dir` uses
  one rule only; `--scope all` reports every job. `--session ID` and `--cwd DIR` name the session and the
  directory when the environment does not, and `--every SEC` sets how often the daemon is asked (2).
- **What is left out.** Anything from before the watcher started. And a result that a wait call already returned
  (`daleq_wait`, `daleq_submit` with `wait_sec`, `daleq submit --wait`, `daleq wait`, and `daleq cancel`, which
  waits briefly), to whoever called it: that caller has the result, and a second copy would cost the agent a turn.
  `--waited` reports those too. A line comes 2 to 4 seconds after the event.
- **Bursts.** Claude Code may hold back monitor lines that come too fast, so one poll prints at most 8: the jobs
  that did not succeed first, then a count of the rest.
- **The daemon.** `daleq watch` never starts it, and keeps asking while it is away (after `daleq stop`, during an
  update). A job that ended meanwhile is reported when the daemon answers again.
- **Not a guarantee.** Monitors are an experimental Claude Code feature. They do not start in `claude -p` runs, nor where
  Claude Code has no Monitor tool: on Amazon Bedrock, Google Cloud or Microsoft Foundry, with `DISABLE_TELEMETRY`
  or `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` set, and on Windows without Git Bash. `daleq_wait` and
  `daleq_status` always work, and `notify: "claude"` still resumes a session that is not running. If Claude Code
  is killed, a watcher it left behind ends at the next line it tries to print.
- **Turn it off** with `DALEQ_WATCH=off`, for example in the `env` block of `~/.claude/settings.json`: the monitor
  stays up and reports nothing.

In a terminal, `daleq watch --scope all -v` is a live feed of every job's end.
