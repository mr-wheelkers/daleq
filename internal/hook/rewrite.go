package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/claudeperm"
	"github.com/mr-wheelkers/daleq/internal/shquote"
)

// Rewriting: instead of turning a command away and costing the agent a retry, the hook can hand Claude Code the
// `daleq submit` that the agent would have written next (PreToolUse `updatedInput`). It does so only when nothing
// is left to guess:
//
//   - the Bash tool, not on Windows (there the job would run under cmd.exe, not the bash the command was written
//     for) and not PowerShell;
//   - the whole command line is one dev server or watcher of a kind listed in families, written as plain words:
//     no operators, redirects, pipes, expansions, globs, comments or line breaks, and no argument that needs
//     quoting, so the rewritten line holds nothing of the agent's that a shell could read as code;
//   - no Bash deny or ask rule of Claude Code matches the command (a deny rule would be refused again at submit,
//     an ask rule would be stepped around);
//   - the test guard (guard.go) does not turn the command away: `vitest --watch -u` is a watcher, and it writes
//     snapshots again.
//
// The order for a Bash call is: the test guard (Run), then the rules for commands that wait (PreToolUse), and for
// a command those turn away, Claude Code's deny and ask rules, and only then the rewrite.
//
// The decision sent with the rewrite is "allow", which skips Claude Code's prompt, only where Claude Code would
// run the `daleq submit` without asking anyway: the permission mode is bypassPermissions, or a Bash allow rule
// covers the line. Otherwise it is "ask": the user is shown the rewritten command and decides, so the hook never
// approves a command nobody approved. In dontAsk mode, where nobody can be asked, the command is turned away.
//
// Everything else is turned away as before. DALEQ_HOOK=deny turns rewriting off.

// hookMode reports whether DALEQ_HOOK names a mode; several are separated by commas (strict,deny).
func hookMode(name string) bool {
	for _, m := range strings.Split(os.Getenv("DALEQ_HOOK"), ",") {
		if strings.TrimSpace(m) == name {
			return true
		}
	}
	return false
}

// onWindows is a variable for the tests.
var onWindows = runtime.GOOS == "windows"

// Ready patterns (daleq submit --ready-on). A server is ready when it prints the local address it serves, or one
// of the lines the common dev servers print; a watcher when its first pass is done.
const (
	serverReady = `(?i)https?://(localhost|127\.0\.0\.1|0\.0\.0\.0|\[[0-9a-f:]+\])` +
		`|ready in [0-9]|listening on|compiled successfully`
	watchReady = `(?i)(watching|waiting) for file changes`
)

// family is one kind of command the hook rewrites: what its words look like, joined by single spaces, and when it
// counts as ready.
type family struct {
	re    *regexp.Regexp
	ready string
	env   []string // --env for the job
}

func fam(re, ready string, env ...string) family { return family{regexp.MustCompile(re), ready, env} }

// Python buffers what it prints when its output is not a terminal, so the ready line would come late or never.
const unbuffered = "PYTHONUNBUFFERED=1"

var families = []family{
	// Package scripts: what they start is not known, so they get the general server pattern.
	fam(`^(npm start|(npm|pnpm|yarn|bun) run (dev|start|serve|preview)(:[\w.-]+)?`+
		`|(pnpm|yarn|bun) (dev|start|serve|preview)(:[\w.-]+)?)( .*)?$`, serverReady),
	fam(`^(npx )?vite( (dev|serve|preview)( .*)?| -.*)?$`, serverReady),
	fam(`^(npx )?(next (dev|start)|(nuxt|nuxi|astro) dev|ng serve)( .*)?$`, serverReady),
	fam(`^(npx (-y |--yes )?)?(serve|http-server)( .*)?$`, serverReady),
	fam(`^python[0-9.]* -m http\.server( .*)?$`, serverReady, unbuffered),
	fam(`^(python[0-9.]* )?(\./)?manage\.py runserver( .*)?$`, serverReady, unbuffered),
	fam(`^(python[0-9.]* -m )?uvicorn .+$`, serverReady, unbuffered),
	fam(`^(python[0-9.]* -m )?flask( --app [^ ]+)? run( .*)?$`, serverReady, unbuffered),
	fam(`^php (-S [^ ]+|artisan serve)( .*)?$`, serverReady),
	fam(`^(hugo server|mkdocs serve)( .*)?$`, serverReady),
	fam(`^(npx )?tsc( .*)? (-w|--watch)( .*)?$`, watchReady),
	fam(`^(npx )?vitest( .*)? --watch( .*)?$`, watchReady),
}

// shWords splits a command line into its words the way sh, bash and zsh all would, or reports false when the line
// is anything but words and quoted strings: an operator, a redirect, an expansion, a glob, a comment, a backslash,
// a line break or another control character. Double quotes with nothing to expand inside are read; what the
// shells would expand there is refused.
func shWords(cmd string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	inWord := false
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == ' ':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '\'' || c == '"':
			j := i + 1
			for ; j < len(rs) && rs[j] != c; j++ {
				if rs[j] < 0x20 || rs[j] == 0x7f || (c == '"' && strings.ContainsRune("\\$`", rs[j])) {
					return nil, false
				}
				cur.WriteRune(rs[j])
			}
			if j == len(rs) {
				return nil, false // never closed
			}
			i, inWord = j, true
		case shquote.Plain(string(c), shquote.ShPlain) || c == '@':
			cur.WriteRune(c)
			inWord = true
		default:
			return nil, false
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, len(words) > 0
}

// plainWords reports whether every word reads the same quoted or not, in sh, bash and zsh: then the line is its
// words joined by spaces, and nothing in it can be taken for code. A word that starts with = is not plain (zsh
// expands =name to the path of a program).
func plainWords(words []string) bool {
	for _, w := range words {
		if shquote.Sh(w) != w || w[0] == '=' {
			return false
		}
	}
	return true
}

// rewritable returns the words of a command the hook may rewrite and its family, or false.
func rewritable(cmd string) ([]string, family, bool) {
	words, ok := shWords(cmd)
	if !ok || !plainWords(words) {
		return nil, family{}, false
	}
	flat := strings.Join(words, " ")
	for _, f := range families {
		if f.re.MatchString(flat) {
			return words, f, true
		}
	}
	return nil, family{}, false
}

// submitWords are the words of the `daleq submit` that runs words as a job and waits until it is ready: on this
// machine (--here; a server is used through localhost), in the io pool, for at most maxWait seconds.
func submitWords(words []string, f family, maxWait int) []string {
	out := []string{"daleq", "submit", "--kind", "io", "--here", "--ready-on", f.ready}
	for _, e := range f.env {
		out = append(out, "--env", e)
	}
	out = append(out, "--until-ready", "--max-wait", strconv.Itoa(maxWait), "--")
	return append(out, words...)
}

// maxWaitFor is how long the rewritten call waits for the job to be ready: a little under the tool call's own
// timeout (timeoutMS, 0 = not given: Claude Code's default is two minutes), so that daleq hands back before
// Claude Code gives up on the call.
func maxWaitFor(timeoutMS float64) int {
	if timeoutMS <= 0 {
		return 110
	}
	s := int(timeoutMS/1000) - 10
	if s < 10 {
		s = 10
	}
	if s > 540 {
		s = 540
	}
	return s
}

// held reports whether a Bash deny or ask rule of Claude Code matches one of cmds, or the rules cannot be read.
func held(dirs []string, cmds ...string) bool {
	deny, err := claudeperm.Load(dirs...)
	if err != nil {
		return true
	}
	ask, err := claudeperm.LoadAsk(dirs...)
	if err != nil {
		return true
	}
	for _, c := range cmds {
		if _, hit := claudeperm.DeniedIn(append(deny, ask...), c, claudeperm.Sh); hit {
			return true
		}
	}
	return false
}

// granted reports whether Claude Code would run line, a `daleq submit`, without asking the user.
func granted(permissionMode, line string) bool {
	if permissionMode == "bypassPermissions" {
		return true
	}
	rules, err := claudeperm.LoadAllow(os.Getenv("CLAUDE_PROJECT_DIR"))
	if err != nil {
		return false
	}
	for _, r := range rules {
		if r.Covers(line) {
			return true
		}
	}
	return false
}

// rewrite returns the hook output that replaces a Bash call with a `daleq submit`, or nil when the call is to be
// turned away instead. raw is the hook input, cmd its command.
func rewrite(raw []byte, tool, cmd string) []byte {
	if tool != "Bash" || onWindows || hookMode("deny") {
		return nil
	}
	words, f, ok := rewritable(cmd)
	if !ok {
		return nil
	}
	flat := strings.Join(words, " ")
	why := check(flat, sh, 0)
	if why == "" {
		return nil // nothing the hook turns away by itself (--help; a background run in strict mode)
	}
	var in struct {
		Cwd            string                     `json:"cwd"`
		PermissionMode string                     `json:"permission_mode"`
		ToolInput      map[string]json.RawMessage `json:"tool_input"`
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&in); err != nil {
		return nil
	}
	// Never for a command the test guard turns away. Run asks the guard before it gets here; this holds for any
	// other caller too.
	if Guard(raw) != "" {
		return nil
	}
	wd, _ := os.Getwd()
	if held([]string{in.Cwd, wd}, cmd, flat) {
		return nil
	}
	var timeoutMS float64
	json.Unmarshal(in.ToolInput["timeout"], &timeoutMS)
	maxWait := maxWaitFor(timeoutMS)
	want := submitWords(words, f, maxWait)
	quoted := make([]string, len(want))
	for i, w := range want {
		quoted[i] = shquote.Sh(w)
	}
	line := strings.Join(quoted, " ")
	// The line must read back as exactly the words meant.
	if back, ok := shWords(line); !ok || strings.Join(back, "\x00") != strings.Join(want, "\x00") {
		return nil
	}
	decision := "allow"
	reason := "daleq hook: this command " + why + "; it runs as a daleq job instead (a daleq submit is " +
		"already allowed here)"
	if !granted(in.PermissionMode, line) {
		if in.PermissionMode == "dontAsk" {
			return nil // nobody to ask: the deny message tells the agent more than a refused prompt would
		}
		// Shown to the user in the prompt; in a run where nobody can answer, to the agent with the refusal.
		decision = "ask"
		reason = "The daleq hook rewrote this command: `" + flat + "` " + why + ", so it would run as a daleq job " +
			"instead, which hands back when it is ready and keeps running until cancelled (daleq cancel ID). " +
			"Allow `Bash(daleq submit:*)` to stop being asked; DALEQ_HOOK=deny turns the rewriting off."
	}
	// updatedInput replaces the whole input: keep the other fields, and run in the foreground (the job is what
	// runs on; the call returns when it is ready).
	in.ToolInput["command"], _ = json.Marshal(line)
	delete(in.ToolInput, "run_in_background")
	var out struct {
		H struct {
			Event   string                     `json:"hookEventName"`
			Dec     string                     `json:"permissionDecision"`
			Reason  string                     `json:"permissionDecisionReason"`
			Input   map[string]json.RawMessage `json:"updatedInput"`
			Context string                     `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	out.H.Event, out.H.Dec, out.H.Reason, out.H.Input = "PreToolUse", decision, reason, in.ToolInput
	out.H.Context = RewriteNote(why, line, maxWait)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil
	}
	return b.Bytes()
}

// RewriteNote is what the agent reads next to the result of a call the hook rewrote.
func RewriteNote(why, line string, maxWait int) string {
	return fmt.Sprintf("The daleq hook changed this call: the command %s, so it ran as a daleq job instead (`%s`). "+
		"The first line of the result has the job's id and state, and the job keeps running after the call returns. "+
		"`daleq logs ID --tail 30` shows its output, `daleq wait ID --until-ready` waits for it again, and "+
		"`daleq cancel ID` stops it: cancel it when you no longer need it. Exit 6 means it was not ready within %d s "+
		"and is still running. It counts as ready when a line of its output matches the --ready-on pattern; if the log "+
		"shows it is up without such a line, carry on. To run a command directly instead, append `# daleq:allow`.",
		why, line, maxWait)
}
