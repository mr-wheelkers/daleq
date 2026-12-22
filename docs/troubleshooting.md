# Troubleshooting

- **No daleq tools in Claude Code.** `daleq` is not on PATH, or Claude Code started before it was installed: `/mcp`
  then shows the daleq server as failed, often as `CONNECTION_CLOSED`, because `daleq mcp` could not be started.
  Run `/daleq-setup`, make sure `~/.local/bin` (on Windows, the folder holding `daleq.exe`) is on PATH, and restart
  Claude Code; the Claude desktop app reads PATH only when it starts, so quit it fully (tray icon too) and reopen
  it. `daleq doctor` checks PATH. On Windows, a daleq older than this release could also fail inside the Claude
  desktop app because its home was under AppData ([Windows](windows.md)): `daleq doctor` names that case.
- **The hook blocks a command you want to run directly.** Add `# daleq:allow` to that command. To turn the hook off
  everywhere, set `DALEQ_HOOK=off`, for example in the `env` block of `~/.claude/settings.json`. `DALEQ_HOOK=strict`
  does the opposite and also sends every background Bash or PowerShell run to daleq.
- **The hook starts some commands as daleq jobs itself.** A dev server or watcher that is the whole Bash command
  (`npm run dev`, `pnpm dev`, `vite`, `next dev`, `ng serve`, `python -m http.server`, `manage.py runserver`,
  `uvicorn …`, `flask run`, `php -S …`, `hugo server`, `mkdocs serve`, `serve`, `tsc --watch`, `vitest --watch`) is
  not turned away: the hook replaces it with
  `daleq submit --kind io --here --ready-on '…' --until-ready --max-wait 110 -- <the command>`, so the call returns
  when the server is up, and tells the agent that it has a job to follow and to cancel. A server counts as ready
  when it prints a local URL, `ready in`, `listening on` or `compiled successfully`; a watcher when it prints
  `Watching for file changes` or `Waiting for file changes`. Claude Code runs the replacement without asking only
  where it would run a `daleq submit` unasked anyway: your settings allow it (`Bash(daleq submit:*)` or a wider
  rule such as `Bash(daleq:*)`, in your `settings.json` or the project's `.claude/settings.json` or
  `settings.local.json`), or the session runs with bypassPermissions. Otherwise it asks you, showing the
  `daleq submit` and that the hook rewrote the command, so the hook approves nothing you have not
  ([SECURITY.md](../SECURITY.md#daleq-and-claude-codes-permissions)); in dontAsk mode the command is turned away.
  The hook replaces a command only when all of these hold, and turns it away as before otherwise:
  - No Bash deny or ask rule of yours matches the command.
  - The command is plain words: no `&&`, `;`, `&`, pipe or redirect, no variable or other expansion, no `VAR=value`
    or `sudo` in front, no argument that needs quotes.
  - It is the Bash tool, and not on Windows. PowerShell commands are always turned away.

  Sleeps, polling loops and followed logs are always turned away. `DALEQ_HOOK=deny` turns the replacing off;
  modes combine with a comma (`DALEQ_HOOK=strict,deny`).
- **Claude is sent back to work when it wanted to stop.** The project has a verify gate (`[verify]` in
  `.daleq.toml`) and one of its tasks fails: the message names the job. It gives up by itself after 3 rounds;
  `DALEQ_HOOK=off` turns it off ([Verify gate](projects.md#verify-gate)).
- **What the hook looks at.** Only code: quoted strings, heredoc bodies and comments are text, so a commit message
  that mentions `sleep 5` or `--watch` passes. The bodies of `bash -c '…'`, `sh -c "…"` and
  `powershell -Command '…'` are code and are checked. `sudo`, `env`, `VAR=value`, `nohup`, `npx` and subshell
  parentheses in front of a command do not hide it; `timeout N` in front lets it through when N is under a minute.
  `--help` and `--version` always pass, and so do `docker compose up -d` and `up --wait`. A `while`, `until` or `for`
  loop that sleeps counts as polling; one that reads input (`while read`) does not.
  A loop whose condition is `daleq wait` passes only if it tests for exit 6 (still running) or can leave by itself:
  `until daleq wait ID --max-wait 110; [ $? -ne 6 ]; do :; done`.
- **The test guard blocks an edit.** The project (or you) turned it on, and only you can put tests in scope, by
  starting the session with `DALEQ_GUARD_TESTS=off`: see [Test guard](test-guard.md).
- **Anything else.** `daleq doctor` names what is wrong. The daemon's log is `daemon.log` in [daleq's home](use.md#home),
  and each job's supervisor log is `jobs/<id>/supervisor.log`.
