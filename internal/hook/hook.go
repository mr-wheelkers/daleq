// Package hook is a Claude Code PreToolUse hook for the Bash and PowerShell tools: it turns away commands that wait
// or never end (sleep loops, watchers, dev servers, followed logs) and tells the agent to submit them to daleq.
//
// It reads commands the way a shell would, roughly: heredoc bodies, quoted strings and comments are text, not
// commands, so a commit message that mentions `sleep 5` or `--watch` passes. The bodies of `bash -c '…'`,
// `sh -c "…"` and `powershell -Command '…'` are code, so they are checked like the command around them.
package hook

import (
	"bufio"
	"bytes"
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

// lang is the language a command is written in.
type lang int

const (
	sh   lang = iota // bash, sh and the like
	pwsh             // Windows PowerShell or PowerShell 7
)

// Quoted strings are replaced by \x01N\x02, N indexing the string's contents.
const qOpen, qClose = '\x01', '\x02'

var heredocRe = regexp.MustCompile(`<<(-?)[ \t]*(?:'([^'\n]+)'|"([^"\n]+)"|\\?([A-Za-z_][A-Za-z0-9_]*))`)

// shellBeforeHeredoc matches a line that feeds its heredoc to a shell (`bash <<EOF`), whose body is code.
var shellBeforeHeredoc = regexp.MustCompile(`(^|[\s;&|(])(ba|z|da|k)?sh(\.exe)?(\s+-\w+)*\s*$`)

// dropHeredocs removes heredoc bodies (sh only): they are input to a program, not commands. A body fed to a shell
// is kept.
func dropHeredocs(cmd string) string {
	type doc struct {
		word string
		dash bool // <<- strips leading tabs
		keep bool
	}
	var out []string
	var pending []doc
	for _, line := range strings.Split(cmd, "\n") {
		if len(pending) > 0 {
			d := pending[0]
			t := strings.TrimRight(line, "\r")
			if d.dash {
				t = strings.TrimLeft(t, "\t")
			}
			if t == d.word {
				pending = pending[1:]
				out = append(out, "")
			} else if d.keep {
				out = append(out, line)
			} else {
				out = append(out, "")
			}
			continue
		}
		for _, m := range heredocRe.FindAllStringSubmatchIndex(line, -1) {
			if m[0] > 0 && line[m[0]-1] == '<' { // <<< is a here-string
				continue
			}
			var word string
			for g := 2; g <= 4; g++ {
				if m[2*g] >= 0 {
					word = line[m[2*g]:m[2*g+1]]
				}
			}
			pending = append(pending, doc{word: word, dash: m[3] > m[2], keep: shellBeforeHeredoc.MatchString(line[:m[0]])})
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// scrub replaces quoted strings with placeholders (their contents go to quoted) and drops comments, so that only
// code is left to match against.
func scrub(cmd string, l lang) (code string, quoted []string) {
	var b, q strings.Builder
	rs := []rune(cmd)
	wordStart := func(i int) bool {
		if i == 0 {
			return true
		}
		switch rs[i-1] {
		case ' ', '\t', '\n', '\r', ';', '&', '|', '(', ')':
			return true
		case '{', '}': // ${#var} is a length in sh, not a comment
			return l == pwsh
		}
		return false
	}
	esc := '\\'
	if l == pwsh {
		esc = '`'
	}
	emit := func() {
		b.WriteRune(qOpen)
		b.WriteString(strconv.Itoa(len(quoted)))
		b.WriteRune(qClose)
		quoted = append(quoted, q.String())
		q.Reset()
	}
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case l == pwsh && r == '@' && i+2 < len(rs) && (rs[i+1] == '\'' || rs[i+1] == '"') &&
			(rs[i+2] == '\n' || rs[i+2] == '\r'):
			// A here-string runs to a line that starts with the closing quote and @.
			end := string(rs[i+1]) + "@"
			rest := string(rs[i+2:])
			j := strings.Index(rest, "\n"+end)
			if j < 0 {
				q.WriteString(rest)
				i = len(rs)
			} else {
				q.WriteString(rest[:j])
				i += 2 + len([]rune(rest[:j+1+len(end)])) - 1
			}
			emit()
		case l == pwsh && r == '<' && i+1 < len(rs) && rs[i+1] == '#':
			if j := strings.Index(string(rs[i:]), "#>"); j >= 0 {
				i += len([]rune(string(rs[i:])[:j+2])) - 1
			} else {
				i = len(rs)
			}
		case r == '#' && wordStart(i):
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
		case r == esc && i+1 < len(rs):
			i++
			b.WriteRune(rs[i])
		case r == '\'':
			for i++; i < len(rs); i++ {
				if rs[i] == '\'' {
					if l == pwsh && i+1 < len(rs) && rs[i+1] == '\'' { // '' is a quote inside
						q.WriteRune('\'')
						i++
						continue
					}
					break
				}
				q.WriteRune(rs[i])
			}
			emit()
		case r == '"':
			for i++; i < len(rs); i++ {
				if rs[i] == esc && i+1 < len(rs) {
					i++
					if l == sh && !strings.ContainsRune("\"\\$`\n", rs[i]) {
						q.WriteRune(esc)
					}
					q.WriteRune(rs[i])
					continue
				}
				if rs[i] == '"' {
					break
				}
				q.WriteRune(rs[i])
			}
			emit()
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), quoted
}

// segments splits scrubbed code into simple commands at ; & | newlines, parentheses and backticks (and braces in
// PowerShell, where they delimit blocks).
func segments(code string, l lang) []string {
	return strings.FieldsFunc(code, func(r rune) bool {
		switch r {
		case ';', '&', '|', '\n', '(', ')', '`':
			return true
		case '{', '}':
			return l == pwsh
		}
		return false
	})
}

// Prefixes that do not change what runs: keywords, privilege and environment wrappers, package runners.
var prefixes = []*regexp.Regexp{
	regexp.MustCompile(`^[{!]\s*`),
	regexp.MustCompile(`^(do|then|else|elif|if|while|until|exec|time|nohup|command|builtin|stdbuf(\s+-\S+)*)\s+`),
	regexp.MustCompile(`^(\w+=\S*\s+)+`),
	regexp.MustCompile(`^sudo(\s+(-[ugpChDRT]\s*[^-\s]\S*|--\w[\w-]*(=\S+)?|-\w+))*\s+`),
	regexp.MustCompile(`^env(\s+(-[uSC]\s*\S+|--\w[\w-]*(=\S+)?|-\w*|\w+=\S*))*\s+`),
	regexp.MustCompile(`^(nice|ionice)(\s+-n\s*-?\d+|\s+-[a-z]?-?\d+)*\s+`),
	regexp.MustCompile(`^(npx|bunx|pnpx|(npm|pnpm)\s+exec|(pnpm|yarn)\s+dlx)(\s+(-y|--yes|--no-install|-p\s+\S+|--package(=|\s+)\S+|--))*\s+`),
	regexp.MustCompile(`^(bundle\s+exec|poetry\s+run|uv\s+run|pipenv\s+run)\s+`),
	// `python -m X` runs X; `python script.py` stays as it is.
	regexp.MustCompile(`^(py|python[\d.]*)(\.exe)?\s+(-\w+\s+)*?-m\s+`),
}

var timeoutRe = regexp.MustCompile(`^timeout(\s+(-[sk]\s*\S+|--\w[\w-]*(=\S+)?|-\w+))*\s+(\d+(?:\.\d+)?)([smhd]?)\s+`)

// command strips prefixes from a segment. bounded is true when `timeout` stops it in under a minute.
func command(seg string) (c string, bounded bool) {
	c = strings.TrimSpace(seg)
	for changed := true; changed; {
		changed = false
		if m := timeoutRe.FindStringSubmatch(c); m != nil {
			if seconds(m[4], m[5]) < 60 {
				return "", true
			}
			c = strings.TrimSpace(c[len(m[0]):])
			changed = true
		}
		for _, p := range prefixes {
			if loc := p.FindStringIndex(c); loc != nil && loc[1] > 0 {
				c = strings.TrimSpace(c[loc[1]:])
				changed = true
			}
		}
	}
	return c, false
}

func seconds(n, unit string) float64 {
	if n == "infinity" {
		return 1e18
	}
	f, _ := strconv.ParseFloat(n, 64)
	switch strings.ToLower(unit) {
	case "m":
		f *= 60
	case "h":
		f *= 3600
	case "d":
		f *= 86400
	}
	return f
}

var (
	sleepSh = regexp.MustCompile(`^sleep\s+(infinity|\d+(?:\.\d+)?)([smhd]?)(\s|$)`)
	sleepPs = regexp.MustCompile(`(?i)^(start-sleep|sleep)(\s+-(seconds|s|milliseconds|m|duration))?[\s:]+(\d+(?:\.\d+)?)(\s|$)`)
	isSleep = regexp.MustCompile(`(?i)^(sleep|start-sleep)(\s|$)`)
)

// sleepSeconds is how long a sleep segment sleeps, or 0.
func sleepSeconds(c string, l lang) float64 {
	if l == pwsh {
		m := sleepPs.FindStringSubmatch(c)
		if m == nil {
			return 0
		}
		n, _ := strconv.ParseFloat(m[4], 64)
		if p := strings.ToLower(m[3]); p == "milliseconds" || p == "m" {
			n /= 1000
		}
		return n
	}
	m := sleepSh.FindStringSubmatch(c)
	if m == nil {
		return 0
	}
	return seconds(m[1], m[2])
}

type rule struct {
	re  *regexp.Regexp
	why string
}

func r(re, why string) rule { return rule{regexp.MustCompile(`(?i)` + re), why} }

const (
	never  = "never ends"
	server = "starts a server, which never ends"
)

// Rules on one command with its prefixes stripped. All are case-insensitive (PowerShell is).
var rules = []rule{
	r(`^watch\s`, "runs watch, which "+never),
	r(`^tail\s(.*\s)?(-[a-z0-9]*f[a-z0-9]*|--follow(=\S*)?)(\s|$)`, "follows a file, which "+never),
	r(`^((docker|podman)(\s+compose|-compose)?|kubectl|oc)\s(.*\s)?logs\s(.*\s)?(-[a-z]*f[a-z]*|--follow(=true)?)(\s|$)`,
		"follows logs, which "+never),
	r(`^journalctl\s(.*\s)?(-[a-z]*f[a-z]*|--follow)(\s|$)`, "follows the journal, which "+never),
	r(`^(get-content|gc|cat|type)\s(.*\s)?-wait(\s|$)`, "follows a file, which "+never),
	r(`^wait-(process|job|event)(\s|$)`, "waits on something else to finish"),
	r(`\s--watch(all)?(=true)?(\s|$)`, "runs in watch mode, which "+never),
	r(`^tsc\s(.*\s)?-w(\s|$)`, "runs in watch mode, which "+never),
	r(`^(cargo|dotnet)\s+watch(\s|$)`, "runs in watch mode, which "+never),
	r(`^(kubectl|oc)\s(.*\s)?(-w|--watch-only)(\s|$)`, "watches resources, which "+never),
	r(`^(kubectl|oc)\s+port-forward(\s|$)`, "forwards a port, which "+never),
	r(`^gh\s+run\s+watch(\s|$)`, "watches a CI run"),
	r(`^(serve|http-server|live-server|nodemon|webpack-dev-server|start-storybook)(\.cmd)?(\s|$)`, server),
	r(`^(ng|webpack)\s+serve(\s|$)`, server),
	r(`^(next|nuxt|nuxi|astro|remix|wrangler|vercel|netlify)\s+dev(\s|$)`, server),
	r(`^(next|react-scripts|expo)\s+start(\s|$)`, server),
	r(`^storybook\s+dev(\s|$)`, server),
	r(`^vite(\s+(dev|serve|preview)(\s|$)|\s+-|\s*$)`, server),
	r(`^http\.server(\s|$)`, server),
	r(`^((py|python[\d.]*)(\.exe)?\s+(-\S+\s+)*)?(\S*manage\.py|django(-admin)?)\s+(.*\s)?runserver(\s|$)`, server),
	r(`^((bin/)?rails)\s+s(erver)?(\s|$)`, server),
	r(`^flask\s(.*\s)?run(\s|$)`, server),
	r(`^(uvicorn|gunicorn|hypercorn|daphne|waitress-serve)(\s|$)`, server),
	r(`^php\s+(-S|artisan\s+serve)(\s|$)`, server),
	r(`^(hugo\s+server|jekyll\s+serve|mkdocs\s+serve|streamlit\s+run|jupyter\s+(notebook|lab))(\s|$)`, server),
	r(`^((docker|podman)(\s+compose|-compose))\s(.*\s)?up(\s|$)`, "brings up containers in the foreground"),
}

var (
	helpRe     = regexp.MustCompile(`\s(--help|--version)(\s|$)`)
	detachRe   = regexp.MustCompile(`\s(-d|--detach|--wait(=\S+)?)(\s|$)`)
	waitTimeRe = regexp.MustCompile(`(?i)\s-timeout[\s:]`)
	pmRe       = regexp.MustCompile(`^(npm|pnpm|yarn|bun)(\.cmd|\.exe)?\s`)
	scriptRe   = regexp.MustCompile(`^(dev|start|serve|preview|watch)(:\S+)?$`)
	// Package manager subcommands that do not run a script, so `npm install serve` is not a server.
	pmOther = map[string]bool{"install": true, "i": true, "add": true, "remove": true, "rm": true, "uninstall": true,
		"un": true, "update": true, "upgrade": true, "up": true, "ci": true, "create": true, "init": true,
		"info": true, "view": true, "why": true, "ls": true, "list": true, "outdated": true, "publish": true,
		"pack": true, "link": true, "config": true, "audit": true, "help": true, "search": true, "cache": true}
)

// devScript reports whether a package manager command runs a dev, start, serve, preview or watch script.
func devScript(c string) bool {
	if !pmRe.MatchString(c) {
		return false
	}
	words := strings.Fields(c)[1:]
	for _, w := range words {
		if w == "--" {
			break
		}
		if pmOther[w] {
			return false
		}
	}
	for _, w := range words {
		if w == "--" {
			break
		}
		if scriptRe.MatchString(w) {
			return true
		}
	}
	return false
}

// ruleFor is why one command (prefixes stripped) should go through daleq, or "".
func ruleFor(c string, l lang) string {
	if s := sleepSeconds(c, l); s >= 60 {
		return "sleeps a minute or more"
	}
	if helpRe.MatchString(c) {
		return ""
	}
	if devScript(c) {
		return "starts a dev server, which " + never
	}
	for _, r := range rules {
		if !r.re.MatchString(c) {
			continue
		}
		switch {
		case strings.HasPrefix(r.why, "brings up containers") && detachRe.MatchString(c):
			continue
		case strings.HasPrefix(r.why, "waits on") && waitTimeRe.MatchString(c):
			continue
		}
		return r.why
	}
	return ""
}

var (
	shellBody = regexp.MustCompile(`(?:^|[\s/\\])(?:(ba|z|da|k)?sh|(powershell|pwsh)|cmd)(?:\.exe)?\s+(?:-\S+\s+)*?` +
		`(?i:-[a-z]*c[a-z]*|-command|/c|/k)\s+\x01(\d+)\x02`)
	loopSh       = regexp.MustCompile(`^(while|until|for|select)(\s|$)`)
	loopPs       = regexp.MustCompile(`(?i)^(while|until|for|foreach|do|foreach-object|%)(\s|$)`)
	readLoop     = regexp.MustCompile(`^(while|until)\s+(\w+=\S*\s+)*read(\s|$)`)
	foreverSh    = regexp.MustCompile(`^(while\s+(true|:)|until\s+false)\s*$`)
	foreverPs    = regexp.MustCompile(`(?i)(^|[\s;{}])(while\s*\(\s*\$true\s*\)|for\s*\(\s*;\s*;\s*\))`)
	doneRe       = regexp.MustCompile(`^done(\s|$)`)
	doRe         = regexp.MustCompile(`^do(\s|$)`)
	daleqWait    = regexp.MustCompile(`(?i)^daleq(\.exe)?\s+wait(\s|$)`)
	testsSix     = regexp.MustCompile(`(-(eq|ne|gt|ge|lt|le)|(^|[\s(])[!=]?==?)\s*["']?6\b|\sin\s+6\b`)
	leavesLoop   = regexp.MustCompile(`(?i)(^|[\s;{(])(break|exit|return)(\s|[;})]|$)`)
	quotedRe     = regexp.MustCompile(`\x01(\d+)\x02`)
	untilPs      = regexp.MustCompile(`(?i)\b(?:while|until)\s*\(([^{}]*)`)
	daleqRe      = regexp.MustCompile(`(?i)^daleq(\.exe)?(\s|$)`)
	daleqWaitAny = regexp.MustCompile(`(?i)(^|[\s;|&(){}!])daleq(\.exe)?\s+wait(\s|$)`)
	daleqAsk     = regexp.MustCompile(`(?i)(^|[\s;|&(){}!])daleq(\.exe)?\s+(status|list|ls|logs)(\s|$|[;|&)])`)
	maxNesting   = 4
)

// loop is an open while, until, for or select loop of an sh command.
type loop struct {
	reads bool   // reads input (`while read`)
	cond  bool   // still in the condition, before its do
	waits bool   // the condition runs daleq wait
	text  string // the loop so far, quotes resolved
}

// spins reports whether a loop goes round on daleq wait without telling "still running" (exit 6) from a job that
// ended: once the job ended the other way than it hopes for, daleq wait returns at once, every time.
func (l *loop) spins() bool {
	return l.waits && !testsSix.MatchString(l.text) && !leavesLoop.MatchString(l.text)
}

// waitLoopPs is spins for PowerShell, where the condition looks at daleq wait itself or at its $LASTEXITCODE.
func waitLoopPs(code string) bool {
	if !daleqWaitAny.MatchString(code) || testsSix.MatchString(code) || leavesLoop.MatchString(code) {
		return false
	}
	for _, m := range untilPs.FindAllStringSubmatch(code, -1) {
		if c := strings.ToLower(m[1]); strings.Contains(c, "$lastexitcode") || strings.Contains(c, "$?") || daleqWaitAny.MatchString(c) {
			return true
		}
	}
	return false
}

// withQuotes puts the quoted strings scrub took out back into a segment.
func withQuotes(seg string, quoted []string) string {
	return quotedRe.ReplaceAllStringFunc(seg, func(m string) string {
		if i, err := strconv.Atoi(m[1 : len(m)-1]); err == nil && i < len(quoted) {
			return quoted[i]
		}
		return m
	})
}

// loopsOnWait is why a loop that spins on daleq wait is turned away.
const loopsOnWait = "loops on `daleq wait` without testing for exit 6 (still running)"

// check returns why cmd should go through daleq, or "". depth counts nested shell bodies.
func check(cmd string, l lang, depth int) string {
	if l == sh {
		cmd = dropHeredocs(cmd)
	}
	code, quoted := scrub(cmd, l)
	if l == pwsh && foreverPs.MatchString(code) {
		return "loops until something breaks out of it"
	}
	if l == pwsh && waitLoopPs(code) {
		return loopsOnWait
	}
	var loops []*loop // open sh loops
	anyLoop, anySleep := false, false
	for _, seg := range segments(code, l) {
		seg = strings.TrimSpace(seg)
		head := strings.TrimSpace(strings.TrimLeft(seg, "{! "))
		if l == sh {
			switch {
			case foreverSh.MatchString(head):
				return "loops until something breaks out of it"
			case loopSh.MatchString(head):
				loops = append(loops, &loop{reads: readLoop.MatchString(head), cond: !strings.HasPrefix(head, "for") && !strings.HasPrefix(head, "select")})
			case doRe.MatchString(head) && len(loops) > 0:
				loops[len(loops)-1].cond = false
			case doneRe.MatchString(head) && len(loops) > 0:
				if loops[len(loops)-1].spins() {
					return loopsOnWait
				}
				loops = loops[:len(loops)-1]
			}
			for _, lp := range loops {
				lp.text += withQuotes(seg, quoted) + "\n"
			}
		} else if loopPs.MatchString(head) {
			anyLoop = true
		}
		c, bounded := command(seg)
		if n := len(loops); n > 0 && loops[n-1].cond && daleqWait.MatchString(c) {
			loops[n-1].waits = true
		}
		if bounded || c == "" || daleqRe.MatchString(c) {
			continue
		}
		if isSleep.MatchString(c) {
			anySleep = true
			if l == sh {
				for _, lp := range loops {
					if !lp.reads {
						return pollingLoop(code)
					}
				}
			}
		}
		if why := ruleFor(c, l); why != "" {
			return why
		}
		if depth < maxNesting {
			for _, m := range shellBody.FindAllStringSubmatch(c, -1) {
				i, _ := strconv.Atoi(m[3])
				inner := sh
				if m[2] != "" {
					inner = pwsh
				}
				if why := check(quoted[i], inner, depth+1); why != "" {
					return why
				}
			}
		}
	}
	if l == pwsh && anyLoop && anySleep {
		return pollingLoop(code)
	}
	return ""
}

// pollsDaleq is why a loop that asks daleq about a job between sleeps is turned away. It has an answer of its own:
// such a loop is a wait, which daleq has, and often one that never ends (`daleq status ID | grep running` also
// finds "running 11 tests" in the job's output, and a finished job leaves the short list).
const pollsDaleq = "polls daleq in a loop"

func pollingLoop(code string) string {
	if daleqAsk.MatchString(code) {
		return pollsDaleq
	}
	return "is a polling loop"
}

// Check returns why a Bash command should go through daleq, or "".
func Check(cmd string, background bool) string { return checkTool(cmd, sh, background) }

// CheckPowerShell returns why a PowerShell command should go through daleq, or "".
func CheckPowerShell(cmd string, background bool) string { return checkTool(cmd, pwsh, background) }

func checkTool(cmd string, l lang, background bool) string {
	if strings.Contains(cmd, "# daleq:allow") {
		return ""
	}
	if background {
		// Anything but a daleq call: in strict mode, background runs go through daleq.
		code, _ := scrub(cmd, l)
		for _, seg := range segments(code, l) {
			if c, _ := command(seg); c != "" && !daleqRe.MatchString(c) {
				return "would run in the background, where nothing bounds how long you end up waiting on it"
			}
		}
		return ""
	}
	return check(cmd, l, 0)
}

// PreToolUse reads the hook input and exits 2 with a reason (shown to the agent) to block, 0 to allow.
// DALEQ_HOOK=off disables it. Background runs are left alone unless DALEQ_HOOK=strict: Claude Code bounds them
// itself, and turning all of them away is more than someone who just installed daleq expects.
// A dev server or watcher it would block is instead replaced by its `daleq submit` where that is safe (JSON on
// stdout, exit 0; see rewrite.go), unless DALEQ_HOOK=deny. Modes combine with commas (strict,deny).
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
	var raw bytes.Buffer // the input as read, for rewrite
	if err := json.NewDecoder(io.TeeReader(br, &raw)).Decode(&h); err != nil {
		return 0
	}
	var l lang
	switch h.ToolName {
	case "Bash":
		l = sh
	case "PowerShell":
		l = pwsh
	default:
		return 0
	}
	strict := h.ToolInput.RunInBackground && hookMode("strict")
	why := checkTool(h.ToolInput.Command, l, strict)
	if why == "" && strict {
		// A background run that only calls daleq: still check what it runs directly.
		why = checkTool(h.ToolInput.Command, l, false)
	}
	if why == "" {
		return 0
	}
	if out := rewrite(raw.Bytes(), h.ToolName, h.ToolInput.Command); out != nil {
		stdout.Write(out)
		return 0
	}
	fmt.Fprint(stderr, Message(why, h.ToolName))
	return 2
}

// Message is what the agent reads when a command is turned away.
func Message(why, tool string) string {
	if why == pollsDaleq {
		return "Blocked by the daleq hook: this command " + why + ". Wait for the job with `daleq wait ID` instead " +
			"(or the daleq_wait MCP tool, ≤120s per call): it hands back when the job ends, and its exit code is the " +
			"outcome (0 succeeded, 1 failed, 3 timed out, 5 cancelled, 6 still running: run it again). In the " +
			"foreground give it a " + tool + " timeout of 600000 ms, or add `--max-wait 110`. A loop over `daleq status` " +
			"or `daleq list` can run for ever: status prints the end of the job's output, where a grep finds " +
			"\"running\" or \"failed\" too, and the list leaves out older finished jobs. For the state alone: " +
			"`daleq status ID --state`. If this really must run directly, append `# daleq:allow`. " +
			"The user can turn this hook off with DALEQ_HOOK=off.\n"
	}
	if why == loopsOnWait {
		form := "`until daleq wait ID --max-wait 110; [ $? -ne 6 ]; do :; done`"
		if tool == "PowerShell" {
			form = "`do { daleq wait ID --max-wait 110 } while ($LASTEXITCODE -eq 6)`"
		}
		return "Blocked by the daleq hook: this command " + why + ". `daleq wait` returns at once for a job that ended, " +
			"so a loop that only looks for one outcome runs for ever after any other. One call is usually enough: " +
			"`daleq wait ID` hands back when the job ends, and its exit code is the outcome (0 succeeded, 1 failed, " +
			"3 timed out, 5 cancelled, 6 still running: run it again). To wait longer, go on only for 6: " + form +
			", then `daleq status ID --state` for the outcome. If this really must run directly, append " +
			"`# daleq:allow`. The user can turn this hook off with DALEQ_HOOK=off.\n"
	}
	s := fmt.Sprintf("Blocked by the daleq hook: this command %s. Submit it to daleq instead, which runs it under "+
		"watchdogs and never blocks you: the daleq_submit MCP tool (then daleq_wait, ≤120s per call), or "+
		"`daleq submit --wait -- <cmd>` in the foreground with a %s timeout of 600000 ms (it hands back after 9 min "+
		"with exit 6; `daleq wait ID` resumes; with a shorter timeout, add `--max-wait 110`). "+
		"If the project has a .daleq.toml with tasks (`daleq tasks`), `daleq run NAME` runs one. "+
		"Servers: kind=io with ready_on. ", why, tool)
	if tool == "PowerShell" {
		s += "From PowerShell, prefer the MCP tools: Windows PowerShell 5.1 drops `\"` inside arguments to native " +
			"programs, and daleq runs the command with cmd.exe unless you pass `--shell powershell`. "
	}
	return s + "If this really must run directly, append `# daleq:allow`. " +
		"The user can turn this hook off with DALEQ_HOOK=off.\n"
}
