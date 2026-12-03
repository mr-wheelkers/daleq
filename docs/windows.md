# Windows

daleq runs commands as the Windows shells run them and does not try to make them behave like sh. What that means
for anyone (or any agent) submitting jobs on Windows:

- **Shells.** The default is `cmd.exe`, whoever submits: a command written for bash (`;`, `$VAR`, single quotes,
  `2>/dev/null`) fails or does something else. `--shell bash` and `--shell sh` are Git for Windows' bash and sh,
  with pipefail; they are never the WSL launcher (`C:\Windows\System32\bash.exe`), which would run the job inside
  Linux. `DALEQ_BASH` (or Claude Code's `CLAUDE_CODE_GIT_BASH_PATH`) names another bash.exe. `--shell powershell` is
  Windows PowerShell 5.1, `--shell pwsh` PowerShell 7. To run something in WSL, say so: `wsl -- make test`.
- **No pipefail in cmd.exe**: a pipeline's status is its last command's.
- **`notify` and pool `heal` commands** always run under `cmd.exe`: `%DALEQ_ID%`, `%DALEQ_SLOT%`. The
  `notify: "claude"` preset runs `claude` directly, with no shell, and works the same on every OS.
- **Text encoding.** cmd built-ins and Windows PowerShell 5.1 write piped output in the console's OEM code page, so
  characters outside it come out as `?`. Programs that write UTF-8 themselves are unaffected; for the rest, use
  bash or pwsh, or begin the command with `chcp 65001 >nul & `.
- **Stopping.** A timeout, idle kill or cancel sends CTRL_BREAK to the tree, then terminates the Job Object after
  the 5 s grace. Programs that handle CTRL_BREAK and keep going (`ping` prints statistics) run out the grace. The
  exit code of a killed job is the shell's: 1 under cmd.exe, 3221225786 (0xC000013A, "ended by Ctrl+C") under
  `--shell bash`, and others elsewhere; the state and kill reason say why.
- **CRLF.** Output keeps its `\r\n`. `fail_on`, `ready_on`, `--grep`, the tail and highlights ignore the `\r`, so
  `$` anchors work.
- **Paths.** A job's directory is a Windows path (`C:\src\app`). MCP's `cwd` refuses MSYS paths (`/c/src/app`);
  the CLI gets them already converted when called from Git Bash.
- **Calling the CLI from Windows PowerShell 5.1** loses `"` inside arguments (a PowerShell bug with native
  programs); call it from Git Bash or cmd, or use MCP. A UTF-8 byte order mark that PowerShell puts in front of
  piped input is ignored by `daleq mcp` and `daleq hook`.
- **The hook without Git Bash.** Claude Code runs hook commands with Git Bash, or with PowerShell when Git Bash is
  not installed. The plugin's hook command (`daleq hook pretooluse; exit $LASTEXITCODE`) reads the same in both,
  and the hook covers Claude Code's PowerShell tool as well as Bash. It sets `"onFailure": "continue"`, so if
  `daleq` is not on PATH the tool call goes ahead (Claude Code reports a hook error) instead of being blocked.
  The Stop hook of the verify gate (`daleq hook stop; exit $LASTEXITCODE`) is written the same way.
- **What the hook does differently here.** It never starts a dev server as a daleq job itself on Windows: the job
  would run under cmd.exe, not the bash the command was written for, so the command is turned away as before. The
  test guard covers PowerShell commands (`Remove-Item`, `Move-Item`, `Set-Content`, `Out-File` and their aliases)
  as well as the file tools.
- **Job events.** Claude Code has no Monitor tool on Windows without Git Bash, so the plugin's `daleq watch`
  monitor does not start there; `daleq_wait` always works.
- **Ready probes.** `ready_cmd` runs under the job's shell, which is `cmd.exe` unless the job names another
  (`--shell bash`): write it for that shell.
- **Files in use.** Windows cannot delete a file that is open, so a running job's directory stays until it ends.
- **Home, and the Claude desktop app.** daleq's home is `%USERPROFILE%\.daleq`, not under AppData. The Claude
  desktop app is a packaged (MSIX) app, and Windows virtualizes AppData for every process it starts, `daleq mcp` and
  the daemon included: what they create in `%LOCALAPPDATA%` really lands in
  `%LOCALAPPDATA%\Packages\Claude_…\LocalCache\Local`, which only that app sees, and unix sockets under AppData
  fail there (`connect: An invalid argument was supplied`), even in a folder that exists for real. The user
  profile is not virtualized, so a daleq run from a terminal and one started by the Claude app share one daemon and
  one set of jobs. An older daleq's home in `%LOCALAPPDATA%\daleq` moves there by itself on the first call when
  no daemon or job runs in it (until then it stays in use); a copy of it that only the Claude app could see is
  left alone, and `daleq doctor` says it can be deleted. Set `DALEQ_HOME` to any folder outside AppData (another
  drive, `%TEMP%`) to put it elsewhere; `daleq doctor` fails with an explanation when the home is in a packaged
  app's virtualized storage. `daleq service install` keeps its launcher in `%USERPROFILE%\.daleq` too; run it
  again after upgrading so the scheduled task picks that one up.

Tests: `go test ./...` runs the same tests on Windows as on unix, and needs Git for Windows. The daemon, MCP and CLI
suites are written for sh, so on Windows their jobs run under Git Bash's sh (`internal/suptest`); what cmd.exe does
differently has tests of its own. The iOS plugin is not built on Windows, and its tests are not either.
