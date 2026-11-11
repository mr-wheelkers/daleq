package client

import "os"

// SessionID is the Claude Code session this process runs in, or "". Claude Code sets CLAUDE_CODE_SESSION_ID in the
// environment of the tools and MCP servers it starts; CLAUDE_SESSION_ID is read as well, for callers that set it.
func SessionID() string {
	if s := os.Getenv("CLAUDE_CODE_SESSION_ID"); s != "" {
		return s
	}
	return os.Getenv("CLAUDE_SESSION_ID")
}
