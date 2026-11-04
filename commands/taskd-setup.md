---
description: Install or update taskd (build the binary and put it on PATH)
allowed-tools: Bash(go version:*), Bash(./scripts/install.sh:*), Bash(taskd version:*), Bash(taskd ping:*)
---

Install taskd from this plugin's directory:

1. Check `go version` (Go 1.22+ needed). If Go is missing, tell the user how to install it and stop.
2. Run `./scripts/install.sh` from the plugin root (it builds `taskd` and installs it to `~/.local/bin`).
3. Run `taskd version` and `taskd ping` (this starts the daemon) and report the result.
4. If `~/.local/bin` is not on PATH, tell the user to add it, since the MCP server and the hook call `taskd`.
