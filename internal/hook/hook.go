// Package hook is a Claude Code PreToolUse hook for Bash: it turns away commands that wait or never end
// (sleep loops, watchers, dev servers, background runs) and tells the agent to submit them to taskd instead.
package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

type input struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command         string `json:"command"`
		RunInBackground bool   `json:"run_in_background"`
	} `json:"tool_input"`
}

type rule struct {
	re  *regexp.Regexp
	why string
}

var rules = []rule{
	{regexp.MustCompile(`\bsleep\s+([6-9]\d|\d{3,})\b`), "sleeps a minute or more"},
	{regexp.MustCompile(`\b(while|until)\b[^;]*;\s*do\b`), "is a polling loop"},
	{regexp.MustCompile(`(^|[;&|]\s*)watch\s`), "runs watch (never ends)"},
	{regexp.MustCompile(`\btail\s+(-[a-zA-Z]*f|--follow)`), "follows a file (never ends)"},
	{regexp.MustCompile(`\s--watch\b`), "runs in watch mode (never ends)"},
	{regexp.MustCompile(`\b(npm|pnpm|yarn|bun)\s+(run\s+)?(dev|start|serve)\b`), "starts a dev server (never ends)"},
	{regexp.MustCompile(`\bdocker[\s-]compose\b(\s+\S+)*\s+up\b`), "brings up containers"},
	{regexp.MustCompile(`\bgh\s+run\s+watch\b`), "watches a CI run"},
	{regexp.MustCompile(`\b(python3?\s+-m\s+http\.server|rails\s+s(erver)?|flask\s+run|uvicorn|php\s+-S)\b`), "starts a server (never ends)"},
}

// Check returns why cmd should go through taskd, or "".
func Check(cmd string, background bool) string {
	trimmed := strings.TrimSpace(cmd)
	if strings.HasPrefix(trimmed, "taskd ") || strings.Contains(cmd, "# taskd:allow") {
		return ""
	}
	if background {
		return "would run in the background, where nothing bounds how long you end up waiting on it"
	}
	for _, r := range rules {
		if r.re.MatchString(cmd) {
			if strings.Contains(r.why, "containers") && regexp.MustCompile(`\s(-d|--detach)\b`).MatchString(cmd) {
				continue
			}
			return r.why
		}
	}
	return ""
}

// PreToolUse reads the hook input and exits 2 with a reason (shown to the agent) to block, 0 to allow.
// TASKD_HOOK=off disables it.
func PreToolUse(in io.Reader, stdout, stderr io.Writer) int {
	if os.Getenv("TASKD_HOOK") == "off" {
		return 0
	}
	var h input
	if err := json.NewDecoder(in).Decode(&h); err != nil || h.ToolName != "Bash" {
		return 0
	}
	why := Check(h.ToolInput.Command, h.ToolInput.RunInBackground)
	if why == "" {
		return 0
	}
	fmt.Fprintf(stderr, "Blocked: this command %s. Submit it to taskd instead, which runs it under watchdogs and "+
		"never blocks you: the taskd_submit MCP tool (then taskd_wait, ≤120s per call), or "+
		"`taskd submit --wait -- <cmd>` in the foreground (hands back after 9 min with exit 6; `taskd wait ID` resumes). "+
		"Servers: kind=io with ready_on. If this really must run directly, append `# taskd:allow`.\n", why)
	return 2
}
