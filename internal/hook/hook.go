// Package hook is a Claude Code PreToolUse hook for Bash: it turns away commands that wait or never end
// (sleep loops, watchers, dev servers, background runs) and tells the agent to submit them to daleq instead.
package hook

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type input struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command         string `json:"command"`
		RunInBackground bool   `json:"run_in_background"`
	} `json:"tool_input"`
}

// segments splits a shell command at unquoted ; & && || | and newlines. Rough, but quotes and backslashes are
// respected, which is what matters for telling `daleq submit -- 'a; b'` apart from `a; b`.
func segments(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else if r == '\\' && quote == '"' && i+1 < len(rs) {
				cur.WriteRune(r)
				i++
				r = rs[i]
			}
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			cur.WriteRune(r)
		case r == '\\' && i+1 < len(rs):
			cur.WriteRune(r)
			i++
			cur.WriteRune(rs[i])
		case r == ';' || r == '&' || r == '|' || r == '\n':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

var envPrefix = regexp.MustCompile(`^(\w+=\S*\s+)+`)

// command strips leading VAR=value assignments and wrappers that do not change what runs long.
func command(seg string) string {
	seg = envPrefix.ReplaceAllString(seg, "")
	for _, w := range []string{"exec ", "time ", "nohup ", "command "} {
		seg = strings.TrimPrefix(seg, w)
	}
	return strings.TrimSpace(seg)
}

type rule struct {
	re  *regexp.Regexp
	why string
}

// Rules on one command segment, anchored at the command word where it matters.
var segmentRules = []rule{
	{regexp.MustCompile(`^watch\s`), "runs watch, which never ends"},
	{regexp.MustCompile(`^tail\b.*\s(-[a-zA-Z0-9]*[fF]\b|--follow)`), "follows a file, which never ends"},
	{regexp.MustCompile(`\s--watch(All)?(\s|$)`), "runs in watch mode, which never ends"},
	{regexp.MustCompile(`^(npm|pnpm|yarn|bun)\s+(run\s+)?(dev|start|serve|preview)(\s|$)`), "starts a dev server, which never ends"},
	{regexp.MustCompile(`^(npx\s+)?(serve|http-server|live-server|vite|next\s+dev|nodemon)(\s|$)`), "starts a server, which never ends"},
	{regexp.MustCompile(`^(python3?\s+-m\s+http\.server|rails\s+s(erver)?|flask\s+run|uvicorn|gunicorn|php\s+-S|hugo\s+server|jekyll\s+serve)(\s|$)`), "starts a server, which never ends"},
	{regexp.MustCompile(`^docker[\s-]compose\b.*\sup(\s|$)`), "brings up containers in the foreground"},
	{regexp.MustCompile(`^gh\s+run\s+watch\b`), "watches a CI run"},
	{regexp.MustCompile(`^(kubectl|oc)\s+.*\s(-w|--watch)(\s|$)`), "watches resources, which never ends"},
}

var (
	sleepRe = regexp.MustCompile(`^sleep\s+(\d+(?:\.\d+)?)([smhd]?)(\s|$)`)
	loopRe  = regexp.MustCompile(`(^|[\s;&|(])(while|until)\s`)
	readRe  = regexp.MustCompile(`(while|until)\s+(IFS=\S*\s+)?read\b`)
	sleepIn = regexp.MustCompile(`(^|[\s;&|(])sleep\s`)
	detach  = regexp.MustCompile(`\s(-d|--detach)(\s|$)`)
)

func sleepSeconds(seg string) float64 {
	m := sleepRe.FindStringSubmatch(seg)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	switch m[2] {
	case "m":
		n *= 60
	case "h":
		n *= 3600
	case "d":
		n *= 86400
	}
	return n
}

// Check returns why cmd should go through daleq, or "".
func Check(cmd string, background bool) string {
	if strings.Contains(cmd, "# daleq:allow") {
		return ""
	}
	segs := segments(cmd)
	var rest []string // segments not handed to daleq
	for _, s := range segs {
		if c := command(s); c != "daleq" && !strings.HasPrefix(c, "daleq ") {
			rest = append(rest, c)
		}
	}
	if len(rest) == 0 {
		return ""
	}
	if background {
		return "would run in the background, where nothing bounds how long you end up waiting on it"
	}
	// A polling loop: while/until that sleeps (a `while read` over input is fine).
	joined := strings.Join(rest, "; ")
	if loopRe.MatchString(joined) && sleepIn.MatchString(joined) && !readRe.MatchString(joined) {
		return "is a polling loop"
	}
	for _, c := range rest {
		if sleepSeconds(c) >= 60 {
			return "sleeps a minute or more"
		}
		for _, r := range segmentRules {
			if !r.re.MatchString(c) {
				continue
			}
			if strings.HasPrefix(r.why, "brings up containers") && detach.MatchString(c) {
				continue
			}
			return r.why
		}
	}
	return ""
}

// PreToolUse reads the hook input and exits 2 with a reason (shown to the agent) to block, 0 to allow.
// DALEQ_HOOK=off disables it. Background runs are left alone unless DALEQ_HOOK=strict: Claude Code bounds them
// itself, and turning all of them away is more than someone who just installed daleq expects.
func PreToolUse(in io.Reader, stdout, stderr io.Writer) int {
	mode := os.Getenv("DALEQ_HOOK")
	if mode == "off" {
		return 0
	}
	var h input
	// Skip a UTF-8 byte order mark (Windows tools add one): undecodable input lets the command through, so a BOM
	// would silently turn the hook off.
	br := bufio.NewReader(in)
	if b, err := br.Peek(3); err == nil && string(b) == "\xef\xbb\xbf" {
		br.Discard(3)
	}
	if err := json.NewDecoder(br).Decode(&h); err != nil || h.ToolName != "Bash" {
		return 0
	}
	why := Check(h.ToolInput.Command, h.ToolInput.RunInBackground && mode == "strict")
	if why == "" {
		return 0
	}
	fmt.Fprintf(stderr, "Blocked by the daleq hook: this command %s. Submit it to daleq instead, which runs it under "+
		"watchdogs and never blocks you: the daleq_submit MCP tool (then daleq_wait, ≤120s per call), or "+
		"`daleq submit --wait -- <cmd>` in the foreground (hands back after 9 min with exit 6; `daleq wait ID` resumes). "+
		"If the project has a .daleq.toml with tasks (`daleq tasks`), `daleq run NAME` runs one. "+
		"Servers: kind=io with ready_on. If this really must run directly, append `# daleq:allow`. "+
		"The user can turn this hook off with DALEQ_HOOK=off.\n", why)
	return 2
}
