---
description: Install or update daleq (build the binary and put it on PATH)
allowed-tools: Bash(go version:*), Bash(./scripts/install.sh:*), Bash(daleq version:*), Bash(daleq ping:*)
---

Install daleq from this plugin's directory:

1. Check `go version` (Go 1.22+ needed). If Go is missing, tell the user how to install it and stop.
2. Run `./scripts/install.sh` from the plugin root (it builds `daleq` and installs it to `~/.local/bin`).
3. Run `daleq version` and `daleq ping` (this starts the daemon) and report the result.
4. If `~/.local/bin` is not on PATH, tell the user to add it, since the MCP server and the hook call `daleq`.
