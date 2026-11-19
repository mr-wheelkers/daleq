# daleq with other agents

daleq's MCP server (`daleq mcp`, over stdio) and its CLI are not tied to Claude Code. This page says how to connect
them to Codex CLI, Cursor, GitHub Copilot (the CLI and VS Code) and Gemini CLI.

**None of it is tested.** daleq is developed and tested with Claude Code only. Each section below was written from
that tool's own documentation as it read on 2026-11-19, linked in the section, and nobody has run daleq under these
agents yet. If you try one, please say what happened in a
[GitHub issue](https://github.com/mr-wheelkers/daleq/issues).

## The same for every agent

1. **Install the binary** and put it on PATH: `scripts/install-release.sh` on macOS and Linux, or a download from
   the [releases](https://github.com/mr-wheelkers/daleq/releases) ([Install](../README.md#install)). The plugin and
   `/daleq-setup` are Claude Code's.
2. **Register the MCP server.** The command is `daleq` with the one argument `mcp`. It needs no environment
   variables, and it starts the daemon when needed.
3. **Tell the agent when to use it**, in the instruction file it reads (next heading).
4. **Allow tool calls of two minutes.** `daleq_wait`, and `daleq_submit` with `wait_sec`, hold a call open for up
   to 120 seconds. Where the agent's limit for one MCP tool call is shorter, raise it or have the agent ask for
   less (`max_seconds`, `wait_sec`).

### Instructions for the agent

Only Claude Code loads the plugin's skill. For the others, put a section like this in the instruction file:

```markdown
## daleq

Run long or waiting commands (builds, test suites, installs, dev servers, polling: anything that may take over a
minute) through daleq instead of the shell. With the MCP tools: daleq_submit with the command and the absolute path
of your checkout as cwd, then daleq_wait (at most 120 s per call; call it again while the job is queued or running),
daleq_logs for more output, daleq_cancel to stop it. From the shell: `daleq submit --wait -- CMD` (exit 6 means it
is still running: `daleq wait ID`). `daleq tasks` lists this project's named commands and `daleq run NAME` runs one.
Start dev servers as daleq jobs with kind "io" and a ready_on regex, never in the shell.
```

The whole skill is [skills/daleq/SKILL.md](../skills/daleq/SKILL.md), about 13 KB. Its body can go below that
section where the instruction file has room. What it says about Claude Code's Bash tool (its timeouts,
`run_in_background`) does not apply to other agents.

### What works with Claude Code only

- **The hook.** `daleq hook pretooluse` reads Claude Code's PreToolUse input: JSON on stdin with `tool_name` and
  `tool_input.command`. It acts only when `tool_name` is `Bash` or `PowerShell`, and it turns a command away with
  exit code 2 and the reason on stderr. An agent whose hooks send another tool name gets every command let
  through. Each section below says how close that agent's hooks are.
- **The hook's rewrite.** For a plain dev server command the hook does not exit 2: it prints Claude Code's JSON
  answer (`hookSpecificOutput` with `updatedInput`, the command replaced by a `daleq submit`) and exits 0
  ([README](../README.md#troubleshooting)). An agent that does not apply that answer runs the original command.
  So under another agent set `DALEQ_HOOK=deny`, as the examples below do: the hook then only ever turns commands
  away.
- **The test guard** ([README](../README.md#test-guard)) reads Claude Code's file tools by name (`Edit`, `Write`,
  `MultiEdit`, `NotebookEdit`, with `file_path`, `content`, `old_string` and `new_string`) and shell commands as
  above. Under an agent whose file tool has another name or other fields it sees the shell commands at most.
  `scripts/check-test-integrity.sh` in CI does not depend on the agent.
- **The verify gate.** `daleq hook stop` reads Claude Code's Stop input (`stop_hook_active`,
  `last_assistant_message`) and answers with its JSON (`decision`, `reason`). No section below sets it up.
- **Job events.** The monitor that runs `daleq watch` is part of the Claude Code plugin. Elsewhere `daleq watch`
  in a terminal prints the same lines, and `daleq_wait` is how the agent hears about a job.
- **Deny rules.** daleq refuses a job that matches a `Bash(…)` deny rule in Claude Code's settings. It does not
  read any other agent's permission rules, and a command sent through daleq is not checked by that agent's shell
  rules or sandbox: to the agent it is an argument of `daleq_submit`. Keep that tool on "ask" if you want to see
  each command.
- **Check-ins and `notify: "claude"`** resume a Claude Code session (`claude --resume`). Under another agent, a
  `ready_on` or ready probe server submitted without a timeout is still asked about after an hour, and only `daleq keep` (or the
  `daleq_keep` tool) answers.
- **`daleq init`** writes `CLAUDE.md` and `.claude/settings.json`. Its `.daleq.toml` (tasks, environment) is the
  part every agent uses.
- **`daleq doctor`** warns that no Claude Code hook and MCP server are registered. Without Claude Code that
  warning means nothing.

## Codex CLI

Status: untested.

**MCP server.** Add a table to `~/.codex/config.toml`, or to `.codex/config.toml` in a project Codex trusts:

```toml
# ~/.codex/config.toml
[mcp_servers.daleq]
command = "daleq"
args = ["mcp"]
tool_timeout_sec = 130
```

`tool_timeout_sec` is the limit for one tool call and defaults to 60, which is shorter than a full `daleq_wait`.
`/mcp` in Codex lists the connected servers.

**Instructions.** `AGENTS.md`: `~/.codex/AGENTS.md` for every project, and the files from the project root down to
the working directory. Codex stops adding files at 32 KiB in all (`project_doc_max_bytes`), so the whole skill
takes over a third of that.

**Hook.** Codex has hooks, on by default, in `~/.codex/hooks.json` or `.codex/hooks.json` of a trusted project. Its
`PreToolUse` event matches shell commands as `Bash`, sends `tool_name` and `tool_input.command` on stdin, and
blocks on exit code 2 with the reason from stderr. That is the input daleq's hook reads, so this should work as it
is:

```json
{
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "DALEQ_HOOK=deny daleq hook pretooluse"}]}
    ]
  }
}
```

Codex runs a hook only after you have reviewed and trusted it (`/hooks`).

Sources: [MCP](https://developers.openai.com/codex/mcp),
[AGENTS.md](https://developers.openai.com/codex/guides/agents-md), [hooks](https://developers.openai.com/codex/hooks).

## Cursor

Status: untested.

**MCP server.** `.cursor/mcp.json` in the project, or `~/.cursor/mcp.json` for every project:

```json
{
  "mcpServers": {
    "daleq": {"type": "stdio", "command": "daleq", "args": ["mcp"]}
  }
}
```

Cursor's field table lists `type` as required for a stdio server, while its own examples leave it out.

**Instructions.** `AGENTS.md` in the project root (subdirectories may have their own), or a rule file in
`.cursor/rules/` with the `.mdc` extension and `alwaysApply: true` in its frontmatter.

**Hook.** Cursor has hooks, in `.cursor/hooks.json` or `~/.cursor/hooks.json`. `beforeShellExecution` gets the
command as `command`; `preToolUse` gets `tool_name` and `tool_input`, with `Shell` as the shell tool's name. Exit
code 2 blocks, as in Claude Code. daleq's hook does not know the name `Shell` and does not read a top-level
`command`, so under either event it lets everything through: an adapter that renames the tool would be needed, and
daleq ships none. Cursor's docs also say it can load Claude Code's hooks; the pages read do not say which tool name
those hooks then receive.

Sources: [MCP](https://cursor.com/docs/mcp), [rules](https://cursor.com/docs/rules),
[hooks](https://cursor.com/docs/hooks).

## GitHub Copilot CLI

Status: untested.

**MCP server.** One command, which writes `~/.copilot/mcp-config.json`:

```bash
copilot mcp add daleq -- daleq mcp
```

`/mcp add` inside Copilot CLI asks for the same fields. For one project, the file is `.mcp.json` or
`.github/mcp.json` in the repository, read once you trust the folder:

```json
{
  "mcpServers": {
    "daleq": {"type": "local", "command": "daleq", "args": ["mcp"], "tools": ["*"]}
  }
}
```

**Instructions.** `AGENTS.md`, `.github/copilot-instructions.md`, or `~/.copilot/copilot-instructions.md` for every
project. Copilot CLI also reads `CLAUDE.md`, so the section `daleq init` writes there reaches it.

**Hook.** Copilot CLI has hooks, in `.github/hooks/*.json` in the repository or `~/.copilot/hooks/`. When the event
is written `PreToolUse` (Pascal case), the hook gets `tool_name` and `tool_input`, with Claude Code's tool names
such as `Bash`, and exit code 2 denies the call. That is close to what daleq's hook reads:

```json
{
  "version": 1,
  "hooks": {
    "PreToolUse": [
      {
        "type": "command",
        "bash": "DALEQ_HOOK=deny daleq hook pretooluse",
        "powershell": "$env:DALEQ_HOOK = 'deny'; daleq hook pretooluse; exit $LASTEXITCODE",
        "timeoutSec": 10
      }
    ]
  }
}
```

Three things the reference does not settle: whether `tool_input` carries the shell command as `command`, whether
the reason on stderr reaches the agent, and what the Windows shell tool is called here. And one thing it does: any
other failing exit also denies the call, so if `daleq` is not on PATH this hook blocks every tool.

Sources: [MCP servers](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-mcp-servers),
[custom instructions](https://docs.github.com/en/copilot/reference/custom-instructions-support),
[hooks reference](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-hooks-reference).

## GitHub Copilot in VS Code

Status: untested.

**MCP server.** `.vscode/mcp.json` in the workspace, or the user profile's `mcp.json` (command "MCP: Open User
Configuration"):

```json
{
  "servers": {
    "daleq": {"type": "stdio", "command": "daleq", "args": ["mcp"]}
  }
}
```

From a shell, `code --add-mcp '{"name":"daleq","type":"stdio","command":"daleq","args":["mcp"]}'` adds it to the
user profile. VS Code's reference calls this format the one of its older Local harness, and points new Copilot
setups to the files Copilot CLI reads (`.mcp.json` at the workspace root, `mcp-config.json` in Copilot's home).

**Instructions.** `.github/copilot-instructions.md`, or `AGENTS.md`.

**Hook.** VS Code has agent hooks, labelled a preview. It reads `.github/hooks/*.json`, `~/.copilot/hooks/` and
also the repository's `.claude/settings.json`, where `daleq init --no-plugin` puts daleq's hook. Its page shows a
hook denying a call with JSON on stdout (`permissionDecision`); daleq's hook answers with exit code 2 and stderr
instead, and the page read does not say what VS Code makes of that. Whether the hook has any effect here is not
known.

Sources: [MCP configuration](https://code.visualstudio.com/docs/agents/reference/mcp-configuration),
[custom instructions](https://docs.github.com/en/copilot/reference/custom-instructions-support),
[agent hooks](https://code.visualstudio.com/docs/agent-customization/hooks).

## Gemini CLI

Status: untested. Its documentation says that Antigravity CLI replaced Gemini CLI on 2026-06-18 for unpaid and
Google One users; Antigravity CLI is not covered here.

**MCP server.** One command, which writes `.gemini/settings.json` in the project, or `~/.gemini/settings.json` with
the user scope:

```bash
gemini mcp add --scope user daleq daleq mcp
```

By hand, the same entry is:

```json
{
  "mcpServers": {
    "daleq": {"command": "daleq", "args": ["mcp"]}
  }
}
```

The default limit for a request is 10 minutes, long enough for `daleq_wait`. `/mcp`, or `gemini mcp list` from the
shell, shows the server; a stdio server connects only in a folder you trust.

**Instructions.** `GEMINI.md`: `~/.gemini/GEMINI.md` for every project, and the files in the workspace and the
directories above it. The `context.fileName` setting makes it read `AGENTS.md` as well.

**Hook.** Gemini CLI has hooks, under `hooks` in `settings.json`. `BeforeTool` gets `tool_name` and `tool_input`
on stdin, and exit code 2 blocks the tool with stderr as the reason. Its shell tool is named `run_shell_command`,
which daleq's hook does not know, so as it is the hook lets everything through: an adapter that renames the tool
would be needed, and daleq ships none.

Sources: [MCP servers](https://www.geminicli.com/docs/tools/mcp-server),
[GEMINI.md](https://geminicli.com/docs/cli/gemini-md), [hooks](https://geminicli.com/docs/hooks),
[hooks reference](https://geminicli.com/docs/hooks/reference/).
