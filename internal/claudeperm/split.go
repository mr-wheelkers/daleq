package claudeperm

import (
	"path"
	"regexp"
	"strings"
)

// Shells a job's command may run under, as far as the deny check cares: how it splits and quotes.
const (
	Sh         = "sh"         // sh, bash and the like: ' and " quote, \ escapes, $( ) and ` ` substitute
	Cmd        = "cmd"        // cmd.exe: only " quotes, ^ escapes, & | ( ) separate, names ignore case
	PowerShell = "powershell" // ' and " quote, ` escapes, ; | & { } separate, $( ) substitutes, names ignore case
)

// AnyShell is every shell: what to check against when the one that will run the command is not known.
var AnyShell = []string{Sh, Cmd, PowerShell}

// maxDepth bounds how deep commands nested in strings (sh -c '…', $( ), cmd /c …) are followed.
const maxDepth = 6

// candidates lists the commands cmd runs as far as a prefix rule can tell: the whole of it, each command of a
// compound command under each shell's rules, the commands inside substitutions and inside strings handed to another
// shell (sh -c, cmd /c, powershell -c, eval), each with wrappers (command, env, nohup, xargs, …), shell keywords
// (then, do, …) and a directory on the program (/bin/rm) taken off, and with the program's aliases (ri, erase,
// del, rm and Remove-Item; curl, wget and Invoke-WebRequest). Checking more candidates than a shell would run errs
// towards refusing, which is the side a deny rule is on.
func candidates(cmd string, shells []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	var walk func(cmd string, shells []string, depth int)
	walk = func(cmd string, shells []string, depth int) {
		if depth > maxDepth {
			return
		}
		add(cmd)
		for _, sh := range shells {
			segs, subs := split(cmd, sh)
			for _, sub := range subs {
				walk(sub, []string{sh}, depth+1)
			}
			for _, seg := range segs {
				for _, c := range normalize(seg, sh, func(inner string, innerShells []string) {
					walk(inner, innerShells, depth+1)
				}) {
					add(c)
				}
			}
		}
	}
	walk(cmd, shells, 0)
	return out
}

// split cuts a command into the simple commands it runs under one shell, and returns the bodies of command
// substitutions separately.
func split(cmd, shell string) (segs, subs []string) {
	var cur strings.Builder
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	rs := []rune(cmd)
	var quote rune
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch shell {
		case Cmd:
			switch {
			case quote != 0:
				if r == '"' {
					quote = 0
				}
				cur.WriteRune(r)
			case r == '"':
				quote = r
				cur.WriteRune(r)
			case r == '^' && i+1 < len(rs):
				i++
				cur.WriteRune(rs[i])
			case r == '&' || r == '|' || r == '\n' || r == '(' || r == ')':
				flush()
			default:
				cur.WriteRune(r)
			}
			continue
		}
		escape := '\\'
		if shell == PowerShell {
			escape = '`'
		}
		switch {
		case quote == '\'':
			if r == '\'' {
				quote = 0
			}
			cur.WriteRune(r)
		case r == escape && i+1 < len(rs):
			cur.WriteRune(r)
			i++
			cur.WriteRune(rs[i])
		case r == '$' && i+1 < len(rs) && rs[i+1] == '(':
			body, end := balanced(rs, i+2)
			subs = append(subs, body)
			cur.WriteString("$(" + body + ")")
			i = end
		case shell == Sh && r == '`':
			end := i + 1
			for end < len(rs) && rs[end] != '`' {
				end++
			}
			subs = append(subs, string(rs[i+1:min(end, len(rs))]))
			cur.WriteString(string(rs[i:min(end+1, len(rs))]))
			i = end
		case quote == '"':
			if r == '"' {
				quote = 0
			}
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			cur.WriteRune(r)
		case r == ';' || r == '&' || r == '|' || r == '\n':
			flush()
		case shell == PowerShell && (r == '{' || r == '}'):
			flush()
		case shell == Sh && r == '<' && i+1 < len(rs) && rs[i+1] == '(': // process substitution
			body, end := balanced(rs, i+2)
			subs = append(subs, body)
			i = end
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return segs, subs
}

// balanced returns the text from start to the ) that closes an already opened (, and that )'s index.
func balanced(rs []rune, start int) (string, int) {
	depth := 1
	for i := start; i < len(rs); i++ {
		switch rs[i] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return string(rs[start:i]), i
			}
		}
	}
	return string(rs[start:]), len(rs)
}

var (
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=("[^"]*"|'[^']*'|\S*)\s*`)
	number     = regexp.MustCompile(`^[0-9.]+[smhd]?$`)
)

// keywords start a command without being it (if true; then rm …).
var keywords = map[string]bool{"then": true, "do": true, "else": true, "elif": true, "if": true, "while": true,
	"until": true, "!": true, "time": true, "{": true, "(": true}

// wrappers run the command that follows them, after options of their own.
var wrappers = map[string]bool{"command": true, "builtin": true, "exec": true, "nohup": true, "nice": true,
	"sudo": true, "doas": true, "env": true, "xargs": true, "timeout": true, "stdbuf": true, "setsid": true,
	"ionice": true, "chrt": true, "caffeinate": true, "unbuffer": true, "call": true, "start": true,
	"start-process": true, "busybox": true}

// aliases are names that run the same program on some shell: PowerShell's for Remove-Item and Invoke-WebRequest,
// cmd's erase for del. A rule for one denies them all.
var aliases = func() map[string][]string {
	groups := [][]string{
		{"rm", "del", "erase", "ri", "remove-item"},
		{"curl", "wget", "iwr", "invoke-webrequest", "irm", "invoke-restmethod"},
	}
	m := map[string][]string{}
	for _, g := range groups {
		for _, n := range g {
			m[n] = g
		}
	}
	return m
}()

// programName is the name a word runs as a program: its last path element, lower case, without a Windows
// executable extension.
func programName(w string) string {
	w = strings.Trim(w, `"'`)
	w = strings.ReplaceAll(w, `\`, "/")
	w = strings.ToLower(path.Base(w))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".com", ".ps1"} {
		w = strings.TrimSuffix(w, ext)
	}
	return w
}

// normalize turns one simple command into the forms a rule should be checked against. Commands nested in strings
// are handed to nested with the shell that runs them.
func normalize(seg, shell string, nested func(string, []string)) []string {
	s := strings.TrimSpace(seg)
	for i := 0; i < 16; i++ {
		s = strings.TrimSpace(strings.TrimLeft(s, "@({ "))
		s = strings.TrimSpace(strings.TrimRight(s, ")} "))
		if loc := assignment.FindStringIndex(s); loc != nil && shell != Cmd {
			s = s[loc[1]:]
			continue
		}
		words := strings.Fields(s)
		if len(words) == 0 {
			return nil
		}
		name := programName(words[0])
		rest := strings.TrimSpace(strings.TrimPrefix(s, words[0]))
		switch {
		case keywords[name]:
			s = rest
			continue
		case wrappers[name]:
			s = skipOptions(rest)
			continue
		case name == "sh" || name == "bash" || name == "zsh" || name == "dash" || name == "ksh" || name == "busybox":
			if arg, ok := optionArg(rest, func(o string) bool { return strings.HasPrefix(o, "-") && strings.Contains(o, "c") }); ok {
				nested(arg, []string{Sh})
			}
		case name == "cmd":
			if arg, ok := optionArg(rest, func(o string) bool { o = strings.ToLower(o); return o == "/c" || o == "/k" || o == "/r" }); ok {
				nested(arg, []string{Cmd})
			}
		case name == "powershell" || name == "pwsh":
			if arg, ok := optionArg(rest, func(o string) bool {
				o = strings.ToLower(o)
				return len(o) > 1 && strings.HasPrefix("-command", o) || o == "/c" || o == "-c"
			}); ok {
				nested(arg, []string{PowerShell})
			}
		case name == "eval" || name == "iex" || name == "invoke-expression" || name == "su":
			nested(unquote(rest), []string{shell})
		}
		for _, flag := range []string{" -exec ", " -execdir ", " -ok ", " -okdir "} {
			if _, after, ok := strings.Cut(s, flag); ok {
				after = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(after), `\;`), "+"))
				nested(after, []string{shell})
			}
		}
		out := []string{s}
		run := name // what the shell runs: the program's own name, without a directory
		if shell == Sh {
			run = strings.TrimSuffix(path.Base(strings.ReplaceAll(strings.Trim(words[0], `"'`), `\`, "/")), ".exe") // sh keeps case
		}
		out = append(out, strings.TrimSpace(run+" "+rest))
		for _, alias := range aliases[name] {
			if alias != name && shell != Sh { // sh has none of these aliases, and its names keep their case
				out = append(out, strings.TrimSpace(alias+" "+rest))
			}
		}
		return out
	}
	return []string{s}
}

// skipOptions drops a wrapper's own options and their values (env's VAR=value, nice -n 5, timeout 10s, sudo -u x,
// start "title" /b) from the front of rest.
func skipOptions(rest string) string {
	for {
		rest = strings.TrimSpace(rest)
		words := strings.Fields(rest)
		if len(words) == 0 {
			return ""
		}
		w := words[0]
		switch {
		case w == "--", number.MatchString(w), assignment.MatchString(w + " "):
		case strings.HasPrefix(w, "-") || (strings.HasPrefix(w, "/") && len(w) <= 3):
			// Short options that take a value as the next word: nice -n 5, sudo -u x, xargs -I {}, timeout -s KILL.
			if len(w) == 2 && strings.ContainsRune("nugsCUIkPLdE", rune(w[1])) && len(words) > 1 && !strings.HasPrefix(words[1], "-") {
				rest = strings.TrimSpace(strings.TrimPrefix(rest, w))
				w = words[1]
			}
		case strings.HasPrefix(w, `"`): // start "title"
			if end := strings.Index(rest[1:], `"`); end >= 0 {
				rest = rest[end+2:]
				continue
			}
			return rest
		default:
			return rest
		}
		rest = strings.TrimPrefix(rest, w)
	}
}

// optionArg finds the first option is accepts in rest and returns everything after it, unquoted: the command a
// shell runs from its -c (or /c) argument.
func optionArg(rest string, is func(string) bool) (string, bool) {
	for {
		rest = strings.TrimSpace(rest)
		w, after, _ := strings.Cut(rest, " ")
		if w == "" {
			return "", false
		}
		if is(w) {
			return unquote(after), true
		}
		if !strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "/") {
			return "", false
		}
		rest = after
	}
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') {
		if end := strings.LastIndexByte(s, s[0]); end > 0 {
			return s[1:end]
		}
	}
	return s
}
