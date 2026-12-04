package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// The shell side of the test guard: commands that write to, move or delete a protected file. It reads a command the
// way the rest of the hook does (scrub, segments), so it sees what is written, not what runs: a path held in a
// variable, built by a program or named inside a script is out of its sight. docs/test-guard.md lists what is not caught.

// Which arguments of a command name the files it changes.
const (
	allArgs  = iota // every argument that is not a flag
	lastArg         // the destination: the last one
	ofArg           // dd's of=FILE
	pipeArgs        // none of its own: what the rest of the command line names (xargs)
	noArgs          // none: with its flag, the command itself rewrites protected files (jest -u)
)

type shellRule struct {
	name *regexp.Regexp // the command, lower case, without its directory; a git command is "git <subcommand>"
	flag *regexp.Regexp // matched against " arg arg … ": the rule only holds when it matches. nil: always
	args int
	tree bool // given a directory, it takes the files under it along
	what string
}

func sr(name, flag string, args int, tree bool, what string) shellRule {
	r := shellRule{name: regexp.MustCompile(`^(` + name + `)$`), args: args, tree: tree, what: what}
	if flag != "" {
		r.flag = regexp.MustCompile(flag)
	}
	return r
}

const changers = `(\S*/)?(rm|mv|sed|gsed|perl|truncate|shred|unlink|tee|cp)`

// shRules is the table for Bash, psRules the one for PowerShell.
var shRules = []shellRule{
	sr(`rm|unlink|rmdir|shred|srm|trash|git rm`, "", allArgs, true, "deletes"),
	sr(`mv|git mv`, "", allArgs, true, "moves"),
	sr(`cp|install|rsync|ln`, "", lastArg, false, "overwrites"),
	sr(`sed|gsed`, `\s(-[a-zA-Z]*i\S*|--in-place\S*)\s`, allArgs, false, "rewrites"),
	sr(`perl|ruby`, `\s-[pnlae0]*i(\.\S+)?[pnlae]*\s`, allArgs, false, "rewrites"),
	sr(`tee|truncate`, "", allArgs, false, "writes to"),
	sr(`dd`, "", ofArg, false, "writes to"),
	sr(`git checkout|git restore`, "", allArgs, false, "replaces"),
	sr(`find`, `\s-delete\s|\s-(exec|execdir|ok|okdir)\s+`+changers+`\s`, allArgs, false, "deletes or rewrites"),
	sr(`xargs`, `\s`+changers+`\s`, pipeArgs, false, "deletes or rewrites"),
	// Test runners told to write their snapshots or golden files again.
	sr(`jest|vitest|playwright`, updateFlags, noArgs, false, "rewrites snapshots"),
	sr(`npm|pnpm|yarn|bun`, `\s\S*test\S*\s(.*\s)?`+updateFlags[2:], noArgs, false, "rewrites snapshots"),
	sr(`pytest`, `\s(--snapshot-update|--force-regen|--inline-snapshot=\S+)\s`, noArgs, false, "rewrites snapshots"),
	sr(`go`, `\stest\s(.*\s)?--?(update|golden|update-golden)(=\S*)?\s`, noArgs, false, "rewrites golden files"),
	sr(`cargo`, `\sinsta\s+(accept|review)\s`, noArgs, false, "rewrites snapshots"),
}

const updateFlags = `\s(-u|--update-?[sS]napshots?(=\S*)?|--update)\s`

var psRules = []shellRule{
	sr(`remove-item|ri|rm|del|erase|rd|rmdir|git rm`, "", allArgs, true, "deletes"),
	sr(`move-item|mi|mv|move|rename-item|rni|ren|git mv`, "", allArgs, true, "moves"),
	sr(`copy-item|cpi|cp|copy`, "", lastArg, false, "overwrites"),
	sr(`set-content|sc|add-content|ac|clear-content|clc|out-file|tee-object|tee`, "", allArgs, false, "writes to"),
	sr(`git checkout|git restore`, "", allArgs, false, "replaces"),
}

var (
	// > FILE, >> FILE, 2> FILE, &> FILE; not >&2 or >(cmd). `>|` is read as `>` first.
	redirectRe = regexp.MustCompile(`>>?\s*([^\s;&|()<>]+)`)
	cdRe       = regexp.MustCompile(`(?i)^(cd|pushd|popd|chdir|set-location|sl|push-location|pop-location)$`)
	quoteRef   = regexp.MustCompile("\x01(\\d+)\x02")
	// Setting the guard's switch: VAR=…, $env:VAR = …, export/set/setx/setenv VAR.
	envSetRe = regexp.MustCompile(`(?i)` + GuardEnv + `\s*=|\b(export|set|setx|setenv)\b[^\n;|&]*\b` + GuardEnv + `\b`)
)

// unquote puts the quoted strings back into a word of scrubbed code.
func unquote(word string, quoted []string) string {
	return quoteRef.ReplaceAllStringFunc(word, func(m string) string {
		if i, err := strconv.Atoi(m[1 : len(m)-1]); err == nil && i < len(quoted) {
			return quoted[i]
		}
		return ""
	})
}

// bare strips the prefixes that do not change what runs. Unlike command, it also looks behind a short `timeout`.
func bare(seg string) string {
	c := strings.TrimSpace(seg)
	for changed := true; changed; {
		changed = false
		if loc := timeoutRe.FindStringIndex(c); loc != nil {
			c, changed = strings.TrimSpace(c[loc[1]:]), true
		}
		for _, p := range prefixes {
			if loc := p.FindStringIndex(c); loc != nil && loc[1] > 0 {
				c, changed = strings.TrimSpace(c[loc[1]:]), true
			}
		}
	}
	return c
}

// gitCommand finds the subcommand of a git call and its arguments. elsewhere is true when -C or --git-dir points git
// at another directory, so relative paths are not ours to resolve.
func gitCommand(args []string) (sub string, rest []string, elsewhere bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" || a == "--git-dir" || a == "--work-tree":
			elsewhere = true
			i++
		case a == "-c":
			i++
		case strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree="):
			elsewhere = true
		case strings.HasPrefix(a, "-"):
		default:
			return strings.ToLower(a), args[i+1:], elsewhere
		}
	}
	return "", nil, elsewhere
}

func guardShell(in *guardInput, l lang, mode string) string {
	for _, p := range policies(in.Cwd, mode) {
		if why := p.checkShell(in.ToolInput.Command, in.Cwd, l, true, 0); why != "" {
			return guardMessage("command "+why, p.source)
		}
	}
	return ""
}

// checkShell says what a command would do that the guard does not allow, or "". known is false once the command
// has changed directory, after which relative paths are judged by how they are written.
func (p *policy) checkShell(cmd, cwd string, l lang, known bool, depth int) string {
	if l == sh {
		cmd = dropHeredocs(cmd)
	}
	code, quoted := scrub(cmd, l)
	set := envSetRe.MatchString(code)
	for _, q := range quoted {
		set = set || strings.HasPrefix(strings.TrimSpace(q), GuardEnv+"=")
	}
	if set {
		return "sets " + GuardEnv + ", and that switch is the user's"
	}
	rules := shRules
	if l == pwsh {
		rules = psRules
	}
	segs := segments(strings.ReplaceAll(code, ">|", ">"), l)
	for _, seg := range segs {
		for _, m := range redirectRe.FindAllStringSubmatch(seg, -1) {
			if hit := p.shellTarget(unquote(m[1], quoted), cwd, l, known, false, false); hit != "" {
				return "writes to " + hit
			}
		}
		c := bare(seg)
		words := strings.Fields(c)
		if len(words) == 0 {
			continue
		}
		name := strings.ToLower(unquote(words[0], quoted))
		name = strings.TrimSuffix(name[strings.LastIndexAny(name, `/\`)+1:], ".exe")
		args := words[1:]
		here := known
		if name == "git" {
			sub, rest, elsewhere := gitCommand(args)
			name, args, here = "git "+sub, rest, known && !elsewhere
		}
		joined := " " + strings.Join(args, " ") + " "
		for _, r := range rules {
			if !r.name.MatchString(name) || r.flag != nil && !r.flag.MatchString(joined) {
				continue
			}
			// git and find expand the patterns they are given themselves, at any depth; xargs gets names from
			// elsewhere on the line. Those words are judged as written.
			if r.args == noArgs {
				return fmt.Sprintf("%s (`%s`)", r.what, strings.TrimSpace(r.flag.FindString(joined)))
			}
			spec := strings.HasPrefix(name, "git ") || name == "find" || r.args == pipeArgs
			for _, w := range r.targets(args, segs, quoted) {
				if hit := p.shellTarget(w, cwd, l, here && r.args != pipeArgs, r.tree, spec); hit != "" {
					return r.what + " " + hit
				}
			}
		}
		if cdRe.MatchString(name) {
			known = false
		}
		if depth < maxNesting {
			for _, m := range shellBody.FindAllStringSubmatch(c, -1) {
				i, _ := strconv.Atoi(m[3])
				inner := sh
				if m[2] != "" {
					inner = pwsh
				}
				if why := p.checkShell(quoted[i], cwd, inner, known, depth+1); why != "" {
					return why
				}
			}
		}
	}
	return ""
}

// targets picks the words of a command that name what it changes, with their quotes put back.
func (r shellRule) targets(args, segs, quoted []string) []string {
	var plain []string // the arguments that are not flags
	if r.args == pipeArgs {
		for _, seg := range segs {
			args = append(args[:len(args):len(args)], strings.Fields(seg)...)
		}
	}
	dashes := false
	for _, a := range args {
		if a == "--" {
			dashes = true
		} else if dashes || !strings.HasPrefix(a, "-") {
			plain = append(plain, unquote(a, quoted))
		}
	}
	switch r.args {
	case lastArg:
		if len(plain) < 2 {
			return nil
		}
		dest := plain[len(plain)-1]
		out := []string{dest}
		for _, src := range plain[:len(plain)-1] { // cp a_test.go dir/ writes dir/a_test.go
			out = append(out, strings.TrimRight(dest, `/\`)+"/"+src[strings.LastIndexAny(src, `/\`)+1:])
		}
		return out
	case ofArg:
		var out []string
		for _, a := range plain {
			if f, ok := strings.CutPrefix(a, "of="); ok {
				out = append(out, f)
			}
		}
		return out
	}
	return plain
}

// shellTarget says which protected thing the word w of a command names, or "". With known and no variable in it
// the word is resolved, so a file that was not there before this branch's work stays free; otherwise (and for a
// pattern the command expands itself, spec) it is judged by how it is written.
func (p *policy) shellTarget(w, cwd string, l lang, known, tree, spec bool) string {
	w = strings.TrimSpace(w)
	if l == pwsh {
		w = strings.ReplaceAll(w, `\`, "/")
	}
	if w == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(w, "~/") {
		w = filepath.Join(home, w[2:])
	}
	meta := strings.ContainsAny(w, "*?[")
	if !strings.ContainsAny(w, "$`{%") && (filepath.IsAbs(w) || known) && !(meta && spec) {
		abs := filepath.Clean(w)
		if !filepath.IsAbs(w) {
			abs = filepath.Join(cwd, w)
		}
		paths := []string{abs}
		if meta {
			paths, _ = filepath.Glob(abs)
		}
		for i, path := range paths {
			if i >= 1000 {
				break
			}
			if meta && strings.HasPrefix(filepath.Base(path), ".") && !strings.HasPrefix(filepath.Base(abs), ".") {
				continue // the shell's * leaves dot files alone
			}
			if hit := p.onPath(path, tree); hit != "" {
				return hit
			}
		}
		if len(paths) > 0 {
			return ""
		}
	}
	rel := strings.TrimPrefix(filepath.ToSlash(w), "./")
	if isSwitch(filepath.FromSlash(rel)) {
		return "the guard's own settings (" + w + ")"
	}
	tries := []string{rel}
	if tree {
		tries = append(tries, strings.TrimRight(rel, "/")+"/")
	}
	for _, t := range tries {
		if kind, pattern := p.match(t); kind != "" {
			return fmt.Sprintf("what may be an existing %s (%s matches %s, and the guard cannot tell from here "+
				"which files that is)", kind, w, pattern)
		}
	}
	return ""
}

// onPath says which protected thing the path is or, for a directory a command takes whole, holds.
func (p *policy) onPath(abs string, tree bool) string {
	if isSwitch(abs) {
		return fmt.Sprintf("the guard's own settings (%s) from the shell, where the guard cannot read the change; "+
			"use the Edit tool for it", p.rel(abs))
	}
	if !p.inside(abs) {
		return "" // a scratch file or another project: not this checkout's tests
	}
	if kind, _ := p.classify(abs); kind != "" {
		if p.existing(abs) {
			return fmt.Sprintf("an existing %s (%s)", kind, p.rel(abs))
		}
		return ""
	}
	// A directory: one the command takes whole (rm -r, mv), or one that is protected as a whole (Tests/).
	if kind, _ := p.match(p.rel(abs) + "/"); tree || kind != "" {
		if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
			if name := p.protectedUnder(abs); name != "" {
				return fmt.Sprintf("a directory with existing tests in it (%s holds %s)", p.rel(abs), name)
			}
		}
	}
	return ""
}
