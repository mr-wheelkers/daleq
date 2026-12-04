package main

// TestDocs checks what the documentation says against the program: every `daleq …` command and flag against
// `daleq <command> --help`, MCP tools and their arguments against tools/list, .daleq.toml examples and key lists
// against the project parser, config.json keys against the daemon's Config, DALEQ_* variables and field names
// against the source, and relative links and repository paths against the files. scripts/check-docs.sh runs it,
// and CI runs that.
//
// It only looks at text in code formatting (`spans` and fenced blocks), plus links. What it cannot check (defaults,
// timings, behaviour described in prose, code spans no rule recognises) is listed as "assumption" with -v.
//
// When it fails on something that is right:
//   - another program's flag (`--watch`) or name (`node_modules`): add it to foreignFlags or foreignNames;
//   - a line of output written as code that starts with "daleq word": add the word to notCommands;
//   - a flag or command the program accepts but `--help` does not list: add it to the help text (or, for
//     something left out on purpose, to notInHelp with the reason).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/mcp"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/project"
	"github.com/mr-wheelkers/daleq/internal/server"
)

// docsRoot is the repository root, seen from this package's directory.
const docsRoot = "../.."

// docsChecked are the documents whose commands, flags and names are checked. A page about other programs
// (otherTools) is full of their names and paths, so the rules that would take those for daleq's are off there.
var docsChecked = []struct {
	glob       string
	otherTools bool
}{
	{"README.md", false},
	{"SECURITY.md", false},
	{"docs/*.md", false},
	{"docs/agents.md", true},
	{"skills/*/SKILL.md", false},
	{"commands/*.md", false},
}

// docsLinked are checked for links only: IDEAS.md describes what is not built.
var docsLinked = []string{"IDEAS.md"}

// notInHelp are commands the program accepts and `daleq --help` leaves out on purpose.
var notInHelp = map[string]string{
	"ping":      "a diagnostic the setup command uses; doctor is the documented one",
	"supervise": "internal: the daemon starts it, one per job",
	"help":      "prints the usage text",
}

// notCommands are words that follow "daleq " in code formatting without being a command.
var notCommands = map[string]bool{}

// foreignFlags are flags of other programs that the docs mention on their own.
var foreignFlags = map[string]string{
	"--watch":   "watch modes of test runners and bundlers, which the hook turns away",
	"--help":    "any program's; the hook lets it pass",
	"--version": "any program's; the hook lets it pass",
	"-o":        "the output flag of a job's own command, which the fingerprint leaves out",
	"--out":     "the same",
	"-dirty":    "not a flag: the suffix `daleq version` gives a build with uncommitted changes",
	// Coverage thresholds the test guard reads in other tools' command lines.
	"--cov-fail-under": "pytest-cov's flag",
	"--fail-under":     "coverage.py's flag",
}

// foreignNames are snake_case names in code formatting that belong to other programs.
var foreignNames = map[string]string{
	"node_modules": "npm's directory, in a lock name",
	"TOOL_BIN":     "the README's example of a project variable",
	// Coverage thresholds the test guard reads in other tools' files.
	"fail_under":   "coverage.py's setting",
	"MIN_COVERAGE": "an example of a variable name in a Makefile or CI file",
	// Claude Code's own settings, under which it has no Monitor tool and so starts no `daleq watch`.
	"DISABLE_TELEMETRY":                        "Claude Code's variable",
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "Claude Code's variable",
}

type docSpan struct {
	file string
	line int
	text string // inline code: whitespace collapsed; block: one line as written
	para int    // inline code: the paragraph (or list item) it is in, counted per file
	used bool   // a rule looked at it
}

type docBlock struct {
	file  string
	line  int // of the opening fence
	lang  string
	lines []string
}

type docText struct {
	file       string
	otherTools bool
	lines      []string
	spans      []*docSpan
	blocks     []*docBlock
	paras      map[int]string // paragraph text outside fences, by number
	paraLine   map[int]int
}

var (
	fenceRE    = regexp.MustCompile("^\\s*(```+|~~~+)\\s*([A-Za-z0-9_+-]*)")
	listItemRE = regexp.MustCompile(`^\s*([-*+]|\d+[.)])\s`)
	spaceRE    = regexp.MustCompile(`\s+`)
)

// parseDoc splits a markdown file into fenced blocks, and paragraphs with their inline code spans. A ```markdown
// block is prose with its own code spans, so it is read as text.
func parseDoc(file, content string, otherTools bool) *docText {
	d := &docText{file: file, otherTools: otherTools, paras: map[int]string{}, paraLine: map[int]int{}}
	d.lines = strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var para []string
	paraStart, paraN := 0, 0
	flush := func() {
		if len(para) == 0 {
			return
		}
		paraN++
		text := strings.Join(para, "\n")
		d.paras[paraN], d.paraLine[paraN] = text, paraStart
		for _, sp := range codeSpans(text) {
			d.spans = append(d.spans, &docSpan{file: file, line: paraStart + strings.Count(text[:sp[0]], "\n"),
				text: strings.TrimSpace(spaceRE.ReplaceAllString(text[sp[0]:sp[1]], " ")), para: paraN})
		}
		para = nil
	}
	var block *docBlock
	fence, prose := "", false
	for i, l := range d.lines {
		if m := fenceRE.FindStringSubmatch(l); m != nil && (fence == "" || strings.HasPrefix(strings.TrimSpace(l), fence)) {
			flush()
			if fence == "" {
				fence = m[1]
				lang := strings.ToLower(m[2])
				prose = lang == "markdown" || lang == "md"
				block = &docBlock{file: file, line: i + 1, lang: lang}
			} else {
				if !prose {
					d.blocks = append(d.blocks, block)
				}
				fence, prose, block = "", false, nil
			}
			continue
		}
		if fence != "" && !prose {
			block.lines = append(block.lines, l)
			continue
		}
		if strings.TrimSpace(l) == "" {
			flush()
			continue
		}
		if listItemRE.MatchString(l) || strings.HasPrefix(l, "#") {
			flush()
		}
		if len(para) == 0 {
			paraStart = i + 1
		}
		para = append(para, l)
	}
	flush()
	return d
}

// codeSpans finds inline code in text: a run of backticks up to the next run of the same length.
func codeSpans(text string) [][2]int {
	var out [][2]int
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		n := 0
		for i+n < len(text) && text[i+n] == '`' {
			n++
		}
		start := i + n
		end := -1
		for j := start; j < len(text); j++ {
			if text[j] != '`' {
				continue
			}
			k := 0
			for j+k < len(text) && text[j+k] == '`' {
				k++
			}
			if k == n {
				end = j
				break
			}
			j += k - 1
		}
		if end < 0 {
			i = start
			continue
		}
		out = append(out, [2]int{start, end})
		i = end + n
	}
	return out
}

// docsFacts is what the program itself says.
type docsFacts struct {
	commands   map[string]bool            // from `daleq --help`
	subs       map[string]map[string]bool // commands whose next word is one of a fixed set (cluster, service, hook)
	flags      map[string]map[string]bool // per command, from `daleq <command> --help`
	allFlags   map[string]bool
	tools      map[string]map[string]bool // MCP tool → its arguments
	toolArgs   map[string]bool            // every argument of every tool, nested ones too
	configKeys map[string]bool            // config.json
	source     string                     // the non-test Go source, the scripts and the hook config
	names      map[string]bool            // quoted names and JSON tags in the Go source
	tomlDir    string
}

var (
	usageLineRE = regexp.MustCompile(`^  daleq ([a-z][a-z-]*)(?: (\S+))?`)
	helpFlagRE  = regexp.MustCompile(`(?:^|[\s\[|/(,])(--?[a-z][a-z-]*)`)
	subWordsRE  = regexp.MustCompile(`^[a-z][a-z-]*(\|[a-z][a-z-]*)*$`)
	jsonTagRE   = regexp.MustCompile(`json:"([a-z][a-z0-9_]*)`)
	quotedRE    = regexp.MustCompile(`"([a-z][a-z0-9_.]*)"`)
)

func helpText(t *testing.T, args ...string) string {
	t.Helper()
	var out, errb bytes.Buffer
	if code := run(args, &out, &errb); code != 0 {
		t.Fatalf("daleq %s: exit %d: %s", strings.Join(args, " "), code, errb.String())
	}
	return out.String()
}

func gatherFacts(t *testing.T) *docsFacts {
	t.Helper()
	f := &docsFacts{commands: map[string]bool{}, subs: map[string]map[string]bool{}, flags: map[string]map[string]bool{},
		allFlags: map[string]bool{}, tools: map[string]map[string]bool{}, toolArgs: map[string]bool{},
		configKeys: map[string]bool{}, names: map[string]bool{}, tomlDir: t.TempDir()}

	// Commands, and which of them take a fixed word next.
	free := map[string]bool{}
	for _, text := range []string{helpText(t, "--help"), helpText(t, "cluster", "--help")} {
		for _, l := range strings.Split(text, "\n") {
			m := usageLineRE.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			f.commands[m[1]] = true
			if !subWordsRE.MatchString(m[2]) {
				free[m[1]] = true
				continue
			}
			if f.subs[m[1]] == nil {
				f.subs[m[1]] = map[string]bool{}
			}
			for _, w := range strings.Split(m[2], "|") {
				f.subs[m[1]][w] = true
			}
		}
	}
	for c := range free {
		delete(f.subs, c)
	}
	for c := range f.commands {
		f.flags[c] = map[string]bool{}
		for _, m := range helpFlagRE.FindAllStringSubmatch(helpText(t, c, "--help"), -1) {
			f.flags[c][m[1]] = true
			f.allFlags[m[1]] = true
		}
	}
	f.commands["ls"], f.flags["ls"] = true, f.flags["list"]
	f.commands["log"], f.flags["log"] = true, f.flags["logs"]
	for c := range notInHelp {
		f.commands[c], f.flags[c] = true, map[string]bool{}
	}

	// MCP tools, as `daleq mcp` lists them.
	var out bytes.Buffer
	if err := mcp.Serve(client.Client{}, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil || len(listed.Result.Tools) == 0 {
		t.Fatalf("tools/list: %v: %s", err, out.String())
	}
	for _, tool := range listed.Result.Tools {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		json.Unmarshal(tool.InputSchema, &schema)
		f.tools[tool.Name] = map[string]bool{}
		for k := range schema.Properties {
			f.tools[tool.Name][k] = true
		}
		var walk func(v any)
		walk = func(v any) {
			switch x := v.(type) {
			case map[string]any:
				if props, ok := x["properties"].(map[string]any); ok {
					for k := range props {
						f.toolArgs[k] = true
					}
				}
				for _, c := range x {
					walk(c)
				}
			case []any:
				for _, c := range x {
					walk(c)
				}
			}
		}
		var whole any
		json.Unmarshal(tool.InputSchema, &whole)
		walk(whole)
	}

	// config.json keys.
	ct := reflect.TypeOf(server.Config{})
	for i := 0; i < ct.NumField(); i++ {
		if tag := strings.Split(ct.Field(i).Tag.Get("json"), ",")[0]; tag != "" && tag != "-" {
			f.configKeys[tag] = true
		}
	}

	// The source: names it quotes, and its text for DALEQ_* variables.
	var src strings.Builder
	for _, dir := range []string{"cmd", "internal", "skills"} {
		filepath.WalkDir(filepath.Join(docsRoot, dir), func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			data, _ := os.ReadFile(p)
			src.Write(data)
			for _, m := range jsonTagRE.FindAllSubmatch(data, -1) {
				f.names[string(m[1])] = true
			}
			for _, m := range quotedRE.FindAllSubmatch(data, -1) {
				for _, part := range strings.Split(string(m[1]), ".") {
					f.names[part] = true
				}
			}
			return nil
		})
	}
	for _, g := range []string{"scripts/*", "hooks/*.json", ".github/workflows/*.yml"} {
		paths, _ := filepath.Glob(filepath.Join(docsRoot, g))
		for _, p := range paths {
			data, _ := os.ReadFile(p)
			src.Write(data)
		}
	}
	f.source = src.String()

	// A checkout of its own for .daleq.toml probes: an empty .git makes it the root, whatever is above it.
	if err := os.Mkdir(filepath.Join(f.tomlDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

// toml runs text through the project parser as a .daleq.toml and returns what it did not accept.
func (f *docsFacts) toml(text string) (ignored []string, err error) {
	if err := os.WriteFile(filepath.Join(f.tomlDir, project.File), []byte(text), 0o644); err != nil {
		return nil, err
	}
	applied, err := project.Apply(&model.Request{Cwd: f.tomlDir, Cmd: "true"})
	return applied.Ignored, err
}

// tomlKey reports whether table.key is a key the project parser knows (whatever its value should be).
func (f *docsFacts) tomlKey(table, key string) bool {
	text := fmt.Sprintf("[%s]\n%s = \"x\"\n", table, key)
	if table == "tasks" {
		if key == "cmd" {
			return true
		}
		text = fmt.Sprintf("[tasks.probe]\ncmd = \"x\"\n%s = \"x\"\n", key)
	}
	ignored, err := f.toml(text)
	return err != nil || len(ignored) == 0 // an error is about the value: the key was recognised
}

var (
	invocationRE = regexp.MustCompile(`(?:^|[\s(;&|=])daleq(?:\.exe)? ([a-z][a-z-]*)(?:$|[\s;)|&'"])`)
	wordRE       = regexp.MustCompile(`^[a-z][a-z-]*$`)
	shellLangRE  = regexp.MustCompile(`^(bash|sh|shell|zsh|console|powershell|pwsh|cmd|bat)$`)
	promptRE     = regexp.MustCompile(`^\s*(?:\$ )?daleq(?:\.exe)? `)
	quotedArgRE  = regexp.MustCompile(`'[^']*'|"[^"]*"`)
	flagTokenRE  = regexp.MustCompile(`^(--?[a-z][a-z-]*)`)
	toolRE       = regexp.MustCompile(`\bdaleq_[a-z]+(?:_[a-z]+)*\b`)
	toolCallRE   = regexp.MustCompile(`^(daleq_[a-z_]+) (\{.*\})$`)
	jsonKeyRE    = regexp.MustCompile(`"([A-Za-z_][A-Za-z0-9_]*)"\s*:`)
	snakeRE      = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)+$`)
	jsonNameRE   = regexp.MustCompile(`^"([a-z][a-z0-9_]*)"(?::.*)?$`)
	argValueRE   = regexp.MustCompile(`^([a-z][a-z0-9_]*): (?:\d+|true|false|"[^"]*"|\[.*\]|[a-z]+)$`)
	mcpNamesRE   = regexp.MustCompile("MCP:? ((?:`[a-z_]+`(?:, | and |,? or )?)+)")
	tableKeysRE  = regexp.MustCompile("`\\[([a-z]+)\\]` \\(((?:`[a-z_]+`(?:, | and )?)+)\\)")
	tableNoteRE  = regexp.MustCompile(`^\[([a-z]+)\]\s+#\s*([a-z_]+(?:, [a-z_]+)*)\s*$`)
	inlineTomlRE = regexp.MustCompile(`^(\[[A-Za-z0-9_.-]+\])\s+([A-Za-z0-9_]+\s*=.*)$`)
	identRE      = regexp.MustCompile("`([a-z][a-z0-9_]*)`")
	envVarRE     = regexp.MustCompile(`\bDALEQ_[A-Z0-9_]*[A-Z0-9_]`)
	linkRE       = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	repoPathRE   = regexp.MustCompile(`^(scripts|docs|skills|hooks|commands|cmd|internal|\.github|\.claude-plugin)/[^\s*<>{}$]+$`)
	assetRE      = regexp.MustCompile(`^daleq_(windows|linux|darwin)\b`)
	slashCmdRE   = regexp.MustCompile(`^/daleq-[a-z-]+$`)
	capsRE       = regexp.MustCompile(`^(\$?[A-Z][A-Z0-9]*(_[A-Z0-9]+)+(_\*)?|\*_[A-Z]+|[A-Z]{2,}_\*)$`)
)

type docsCheck struct {
	f       *docsFacts
	fails   []string
	checked map[string]int  // what was checked, by kind, for the summary
	covered map[string]bool // file, paragraph and name of an inline span that a paragraph rule checked
	lists   int             // key lists found
}

func newDocsCheck(f *docsFacts) *docsCheck {
	return &docsCheck{f: f, checked: map[string]int{}, covered: map[string]bool{}}
}

func (c *docsCheck) cover(file string, para int, name string) {
	c.covered[fmt.Sprintf("%s\x00%d\x00%s", file, para, name)] = true
}

func (c *docsCheck) failf(file string, line int, format string, args ...any) {
	c.fails = append(c.fails, fmt.Sprintf("%s:%d: %s", file, line, fmt.Sprintf(format, args...)))
}

// flagTokens are the flags in a piece of command line or usage syntax: `[--tail N | --offset N]`, `--kind cpu|io`.
func flagTokens(s string) []string {
	var out []string
	for _, tok := range strings.Fields(quotedArgRE.ReplaceAllString(s, " ")) {
		for _, part := range strings.FieldsFunc(tok, func(r rune) bool { return strings.ContainsRune("[]()|,;/", r) }) {
			if m := flagTokenRE.FindString(part); m != "" && m != "-" && m != "--" {
				out = append(out, m)
			}
		}
	}
	return out
}

// commandEnd cuts a command line where daleq's own arguments end: at the " -- " before the job's command or at the
// next command. In usage syntax a | inside [brackets] separates alternatives and does not end it.
func commandEnd(s string) string {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '[':
			depth++
		case s[i] == ']':
			depth--
		case s[i] == '\'' || s[i] == '"':
			if j := strings.IndexByte(s[i+1:], s[i]); j >= 0 {
				i += j + 1
			}
		case strings.HasPrefix(s[i:], " -- ") || s[i:] == " --":
			return s[:i]
		case strings.HasPrefix(s[i:], " && ") || s[i] == ';' || (depth <= 0 && strings.HasPrefix(s[i:], " | ")):
			return s[:i]
		}
	}
	return s
}

// splitComment cuts a line of shell at its comment, which is prose: it may say "any daleq command".
func splitComment(s string) (code, comment string) {
	if strings.HasPrefix(strings.TrimSpace(s), "#") {
		return "", s
	}
	quote := byte(0)
	for i := 0; i+1 < len(s); i++ {
		switch {
		case quote != 0:
			if s[i] == quote {
				quote = 0
			}
		case s[i] == '\'' || s[i] == '"':
			quote = s[i]
		case s[i] == ' ' && s[i+1] == '#':
			return s[:i], s[i+2:]
		}
	}
	return s, ""
}

// invocations checks every "daleq <command> …" in a piece of code: the command, a fixed next word, and the flags
// up to the end of daleq's own arguments; flags in its comment are checked against all of daleq's. It returns the
// last command named, for continuation lines.
func (c *docsCheck) invocations(file string, line int, text string) (last string, found bool) {
	code, comment := splitComment(text)
	for from := 0; from < len(code); {
		m := invocationRE.FindStringSubmatchIndex(code[from:])
		if m == nil {
			break
		}
		cmd, end := code[from+m[2]:from+m[3]], from+m[3]
		if cmd == "daleq" { // `claude mcp add daleq -- daleq mcp`, `ren daleq.exe daleq.old.exe`: look again from the second
			from += m[2] - 1
			continue
		}
		from = end
		if notCommands[cmd] {
			continue
		}
		found = true
		c.checked["commands"]++
		if !c.f.commands[cmd] {
			c.failf(file, line, "`daleq %s`: `daleq --help` lists no command %s", cmd, cmd)
			continue
		}
		last = cmd
		args := commandEnd(code[end:])
		if subs := c.f.subs[cmd]; subs != nil {
			if w := strings.Fields(args); len(w) > 0 && wordRE.MatchString(w[0]) && !subs[w[0]] {
				c.failf(file, line, "`daleq %s %s`: `daleq %s --help` has no %s", cmd, w[0], cmd, w[0])
			}
		}
		for _, fl := range flagTokens(args) {
			c.checked["flags"]++
			if !c.f.flags[cmd][fl] {
				c.failf(file, line, "`daleq %s … %s`: `daleq %s --help` lists no flag %s", cmd, fl, cmd, fl)
			}
		}
	}
	if found {
		c.looseFlags(file, line, comment)
	}
	return last, found
}

// looseFlags checks flags named outside a command line (a span that is only a flag, a comment) against every flag
// daleq has.
func (c *docsCheck) looseFlags(file string, line int, text string) {
	for _, fl := range flagTokens(text) {
		c.checked["flags"]++
		if !c.f.allFlags[fl] && foreignFlags[fl] == "" {
			c.failf(file, line, "`%s`: no daleq command lists this flag in its --help", fl)
		}
	}
}

func (c *docsCheck) name(file string, line int, name, what string) {
	c.checked["names"]++
	if !c.f.names[name] && !c.f.toolArgs[name] && !c.f.configKeys[name] && foreignNames[name] == "" {
		c.failf(file, line, "`%s` (%s): the source has no such name", name, what)
	}
}

func (c *docsCheck) toolCall(file string, line int, tool, object string) {
	args := c.f.tools[tool]
	if args == nil {
		return // reported by the tool name rule
	}
	// Only the object's own keys: skip what is nested in {…} or […] inside it.
	depth, top := 0, strings.Builder{}
	for _, r := range object {
		switch r {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
		if depth == 1 && r != '{' && r != '[' {
			top.WriteRune(r)
		}
	}
	for _, m := range jsonKeyRE.FindAllStringSubmatch(top.String(), -1) {
		c.checked["MCP arguments"]++
		if !args[m[1]] {
			c.failf(file, line, "`%s {\"%s\": …}`: the tool has no argument %s (it has %s)", tool, m[1], m[1], sortedKeys(args))
		}
	}
}

func sortedKeys(m map[string]bool) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

func (c *docsCheck) doc(d *docText) {
	f := c.f
	// Inline code.
	lastTool := map[int]string{} // per paragraph: the MCP tool a bare {…} belongs to
	for _, sp := range d.spans {
		s := sp.text
		if _, ok := c.invocations(sp.file, sp.line, s); ok {
			sp.used = true
		}
		switch {
		case strings.HasPrefix(s, "-") && flagTokenRE.MatchString(s):
			sp.used = true
			c.looseFlags(sp.file, sp.line, s)
		case toolCallRE.MatchString(s):
			m := toolCallRE.FindStringSubmatch(s)
			sp.used, lastTool[sp.para] = true, m[1]
			c.toolCall(sp.file, sp.line, m[1], m[2])
		case strings.HasPrefix(s, `{"`) && lastTool[sp.para] != "":
			sp.used = true
			c.toolCall(sp.file, sp.line, lastTool[sp.para], s)
		case inlineTomlRE.MatchString(s) && !d.otherTools:
			m := inlineTomlRE.FindStringSubmatch(s)
			sp.used = true
			c.tomlText(sp.file, sp.line, m[1]+"\n"+m[2]+"\n")
		case d.otherTools:
		case snakeRE.MatchString(s):
			sp.used = true
			c.name(sp.file, sp.line, s, "a name in code formatting")
		case jsonNameRE.MatchString(s):
			sp.used = true
			c.name(sp.file, sp.line, jsonNameRE.FindStringSubmatch(s)[1], "a JSON key")
		case argValueRE.MatchString(s):
			sp.used = true
			c.checked["MCP arguments"]++
			if k := argValueRE.FindStringSubmatch(s)[1]; !f.toolArgs[k] {
				c.failf(sp.file, sp.line, "`%s`: no MCP tool has an argument %s", s, k)
			}
		case slashCmdRE.MatchString(s):
			sp.used = true
			c.checked["paths"]++
			if _, err := os.Stat(filepath.Join(docsRoot, "commands", s[1:]+".md")); err != nil {
				c.failf(sp.file, sp.line, "`%s`: the plugin has no commands/%s.md", s, s[1:])
			}
		case capsRE.MatchString(s) && !envVarRE.MatchString(s):
			sp.used = true
			c.checked["names"]++
			if n := strings.Trim(s, "$*"); !strings.Contains(f.source, n) && foreignNames[n] == "" {
				c.failf(sp.file, sp.line, "`%s`: the source never names this variable", s)
			}
		case repoPathRE.MatchString(strings.Fields(s + " .")[0]):
			sp.used = true
			c.checked["paths"]++
			p := strings.TrimRight(strings.Fields(s)[0], ".,:;")
			if _, err := os.Stat(filepath.Join(docsRoot, filepath.FromSlash(p))); err != nil {
				c.failf(sp.file, sp.line, "`%s`: no such file in the repository", p)
			}
		}
		if toolRE.MatchString(s) {
			sp.used = true
			if m := toolRE.FindString(s); f.tools[m] != nil && !toolCallRE.MatchString(s) {
				lastTool[sp.para] = m
			}
		}
		if envVarRE.MatchString(s) {
			sp.used = true
		}
	}

	// Fenced blocks.
	for _, b := range d.blocks {
		text := strings.Join(b.lines, "\n")
		switch b.lang {
		case "toml":
			first := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
			if strings.HasPrefix(first, "#") && strings.Contains(first, ".toml") && !strings.Contains(first, ".daleq.") {
				continue // another program's file, named in its first line
			}
			c.tomlText(b.file, b.line, text)
			for i, l := range b.lines {
				if m := tableNoteRE.FindStringSubmatch(l); m != nil {
					for _, k := range strings.Split(m[2], ", ") {
						c.checked["keys"]++
						if !f.tomlKey(m[1], k) {
							c.failf(b.file, b.line+1+i, "[%s] has no key %s in the .daleq.toml parser", m[1], k)
						}
					}
				}
			}
			continue
		case "json":
			c.configJSON(b, text)
			continue
		}
		// A block marked as shell is read as commands. One without a language may be a diagram or output, so only
		// its lines that start with daleq are.
		shell := shellLangRE.MatchString(b.lang)
		if !shell && b.lang != "" {
			continue
		}
		current := ""
		for i, l := range b.lines {
			line := b.line + 1 + i
			if !shell && !promptRE.MatchString(l) {
				continue
			}
			if last, ok := c.invocations(b.file, line, l); ok {
				current = last
				continue
			}
			trimmed := strings.TrimSpace(l)
			switch {
			case current != "" && l != trimmed && strings.HasPrefix(trimmed, "-"): // a usage block's continuation line
				for _, fl := range flagTokens(trimmed) {
					if !f.flags[current][fl] {
						c.failf(b.file, line, "`%s` (continuing daleq %s): `daleq %s --help` lists no such flag", fl, current, current)
					}
				}
			case current != "" && l != trimmed && strings.HasPrefix(trimmed, "#"):
				c.looseFlags(b.file, line, trimmed)
			case trimmed != "":
				current = ""
			}
		}
	}

	// Paragraph text: names after "MCP", key lists.
	for n, text := range d.paras {
		line := d.paraLine[n]
		if d.otherTools {
			continue
		}
		for _, m := range mcpNamesRE.FindAllStringSubmatch(text, -1) {
			for _, k := range identRE.FindAllStringSubmatch(m[1], -1) {
				c.cover(d.file, n, k[1])
				c.checked["MCP arguments"]++
				if !f.toolArgs[k[1]] && f.tools[k[1]] == nil {
					c.failf(d.file, line, "MCP `%s`: no MCP tool or tool argument has that name", k[1])
				}
			}
		}
		flat := spaceRE.ReplaceAllString(text, " ")
		for _, m := range tableKeysRE.FindAllStringSubmatch(flat, -1) {
			for _, k := range identRE.FindAllStringSubmatch(m[2], -1) {
				c.cover(d.file, n, k[1])
				c.checked["keys"]++
				if !f.tomlKey(m[1], k[1]) {
					c.failf(d.file, line, "`[%s]` (`%s`): the .daleq.toml parser has no such key", m[1], k[1])
				}
			}
		}
		c.keyList(d.file, n, line, flat)
	}
	for _, sp := range d.spans {
		if c.covered[fmt.Sprintf("%s\x00%d\x00%s", sp.file, sp.para, sp.text)] {
			sp.used = true
		}
	}

	// Anywhere: MCP tool names, DALEQ_* variables.
	inFence := false
	for i, l := range d.lines {
		if fenceRE.MatchString(l) {
			inFence = !inFence
		}
		for _, m := range toolRE.FindAllString(l, -1) {
			if assetRE.MatchString(m) {
				continue
			}
			c.checked["MCP tools"]++
			if f.tools[m] == nil {
				c.failf(d.file, i+1, "%s: `daleq mcp` lists no such tool (it has %s)", m, sortedKeys(toolNames(f.tools)))
			}
		}
		for _, m := range envVarRE.FindAllString(l, -1) {
			c.checked["DALEQ_* variables"]++
			if !c.envVar(m) {
				c.failf(d.file, i+1, "%s: the source, scripts and hook config never read or set it", m)
			}
		}
	}
}

func toolNames(tools map[string]map[string]bool) map[string]bool {
	out := map[string]bool{}
	for k := range tools {
		out[k] = true
	}
	return out
}

// envVar reports whether the source names the variable, or builds it from a prefix (DALEQ_SLOT_ + the pool).
func (c *docsCheck) envVar(name string) bool {
	if strings.Contains(c.f.source, strings.TrimRight(name, "_")) {
		return true
	}
	for i := strings.LastIndex(strings.TrimRight(name, "_"), "_"); i > len("DALEQ"); i = strings.LastIndex(name[:i], "_") {
		if strings.Contains(c.f.source, name[:i+1]+`"`) {
			return true
		}
	}
	return false
}

func (c *docsCheck) tomlText(file string, line int, text string) {
	c.checked[".daleq.toml examples"]++
	ignored, err := c.f.toml(text)
	if err != nil {
		c.failf(file, line, "this .daleq.toml example does not load: %v", err)
	}
	for _, k := range ignored {
		c.failf(file, line, "this .daleq.toml example has a key the parser does not know: %s", strings.TrimPrefix(k, project.File+": "))
	}
}

// configJSON checks a JSON example that is (part of) config.json: its keys are the daemon's, and below "plugins"
// the snake_case keys are names the source has. Other JSON (another program's file) is left alone.
func (c *docsCheck) configJSON(b *docBlock, text string) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &top); err != nil {
		return
	}
	ours := false
	for k := range top {
		ours = ours || c.f.configKeys[k]
	}
	if !ours {
		return
	}
	c.checked["config.json examples"]++
	for k := range top {
		if !c.f.configKeys[k] {
			c.failf(b.file, b.line, "config.json example: the daemon's config has no key %s (it has %s)", k, sortedKeys(c.f.configKeys))
		}
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if m, ok := v.(map[string]any); ok {
			for k, child := range m {
				if depth == 1 || snakeRE.MatchString(k) {
					c.name(b.file, b.line, k, "in a config.json example")
				}
				walk(child, depth+1)
			}
		}
	}
	var plugins any
	json.Unmarshal(top["plugins"], &plugins)
	walk(plugins, 1)
}

var (
	keyListRE   = regexp.MustCompile(`(?i)\b(keys are|key is optional)\b`)
	sentenceEnd = regexp.MustCompile("[`)]\\.(?: |$)")
)

// keyListsWanted is how many key lists the docs have: README's config.json keys, and a task's keys. Fewer found
// means the wording changed and keyListRE no longer sees one.
const keyListsWanted = 2

// keyList checks a sentence that lists a file's keys ("Its keys are `cmd`, `dir`, …"; "Every key is optional:
// `cpu_budget`, …"): all of them must be keys of one schema, a task of .daleq.toml or config.json.
func (c *docsCheck) keyList(file string, para, line int, text string) {
	for _, loc := range keyListRE.FindAllStringIndex(text, -1) {
		rest := text[loc[1]:]
		if end := sentenceEnd.FindStringIndex(rest); end != nil {
			rest = rest[:end[1]]
		}
		var keys []string
		for _, m := range identRE.FindAllStringSubmatch(rest, -1) {
			keys = append(keys, m[1])
		}
		if len(keys) < 3 {
			continue
		}
		c.lists++
		var notTask, notConfig []string
		for _, k := range keys {
			c.cover(file, para, k)
			c.checked["keys"]++
			if !c.f.tomlKey("tasks", k) {
				notTask = append(notTask, k)
			}
			if !c.f.configKeys[k] {
				notConfig = append(notConfig, k)
			}
		}
		switch {
		case len(notTask) == 0 || len(notConfig) == 0:
		case len(notTask) <= len(notConfig):
			c.failf(file, line, "this list of a task's keys names %s, which the .daleq.toml parser does not know", strings.Join(notTask, ", "))
		default:
			c.failf(file, line, "this list of config.json keys names %s, which the daemon's config does not have", strings.Join(notConfig, ", "))
		}
	}
}

var headingRE = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*\s*$`)

// anchors are the heading anchors of a markdown file, as GitHub makes them.
func anchors(content string) map[string]bool {
	out := map[string]bool{}
	inFence := false
	for _, l := range strings.Split(content, "\n") {
		if fenceRE.MatchString(l) {
			inFence = !inFence
		}
		m := headingRE.FindStringSubmatch(l)
		if inFence || m == nil {
			continue
		}
		var b strings.Builder
		for _, r := range strings.ToLower(m[1]) {
			switch {
			case r == ' ':
				b.WriteByte('-')
			case r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r > 127:
				b.WriteRune(r)
			}
		}
		out[b.String()] = true
	}
	return out
}

func (c *docsCheck) links(file, content string) {
	inFence := false
	for i, l := range strings.Split(content, "\n") {
		if fenceRE.MatchString(l) {
			inFence = !inFence
		}
		if inFence {
			continue
		}
		for _, m := range linkRE.FindAllStringSubmatch(l, -1) {
			target := m[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			path, anchor, _ := strings.Cut(target, "#")
			dest := filepath.Join(docsRoot, filepath.FromSlash(file))
			if path != "" {
				dest = filepath.Join(filepath.Dir(dest), filepath.FromSlash(path))
			}
			data, err := os.ReadFile(dest)
			if err != nil {
				if st, serr := os.Stat(dest); serr == nil && st.IsDir() && anchor == "" {
					continue
				}
				c.failf(file, i+1, "link to %s: no such file", target)
				continue
			}
			c.checked["links"]++
			if anchor != "" && !anchors(string(data))[anchor] {
				c.failf(file, i+1, "link to %s: no heading makes the anchor #%s", target, anchor)
			}
		}
	}
}

func TestDocs(t *testing.T) {
	c := newDocsCheck(gatherFacts(t))
	seen := map[string]int{} // file → index in docs
	var docs []*docText
	for _, group := range docsChecked {
		paths, err := filepath.Glob(filepath.Join(docsRoot, filepath.FromSlash(group.glob)))
		if err != nil || len(paths) == 0 {
			t.Fatalf("%s: no such document (%v)", group.glob, err)
		}
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			rel, _ := filepath.Rel(docsRoot, p)
			rel = filepath.ToSlash(rel)
			d := parseDoc(rel, string(data), group.otherTools)
			if i, ok := seen[rel]; ok {
				docs[i] = d // a later, more specific entry wins
				continue
			}
			seen[rel] = len(docs)
			docs = append(docs, d)
		}
	}
	for _, d := range docs {
		c.doc(d)
		c.links(d.file, strings.Join(d.lines, "\n"))
	}
	for _, p := range docsLinked {
		data, err := os.ReadFile(filepath.Join(docsRoot, p))
		if err != nil {
			t.Fatal(err)
		}
		c.links(p, string(data))
	}
	// The other way round: what the program has, the documents name. A new command or MCP tool is in the README or
	// docs/ (the manual, which the docs site renders), and a new MCP tool in the skill too, which is all an agent reads.
	text := func(match func(file string) bool) string {
		var b strings.Builder
		for _, d := range docs {
			if match(d.file) {
				b.WriteString(strings.Join(d.lines, "\n"))
			}
		}
		return spaceRE.ReplaceAllString(b.String(), " ")
	}
	manual := text(func(f string) bool { return f == "README.md" || strings.HasPrefix(f, "docs/") })
	skill := text(func(f string) bool { return strings.HasSuffix(f, "/SKILL.md") })
	for cmd := range c.f.commands {
		if notInHelp[cmd] == "" && cmd != "ls" && cmd != "log" && !strings.Contains(manual, "daleq "+cmd) {
			c.fails = append(c.fails, fmt.Sprintf("README.md and docs/ never show `daleq %s`, which `daleq --help` lists", cmd))
		}
	}
	for tool := range c.f.tools {
		for name, body := range map[string]string{"README.md and docs/": manual, "the skill": skill} {
			if !regexp.MustCompile(`\b` + tool + `\b`).MatchString(body) {
				c.fails = append(c.fails, fmt.Sprintf("%s never names the MCP tool %s, which `daleq mcp` lists", name, tool))
			}
		}
	}
	if c.lists < keyListsWanted {
		c.fails = append(c.fails, fmt.Sprintf("found %d key lists (sentences with \"keys are\" or \"key is optional\"), expected at least %d: "+
			"if README.md words them differently now, teach keyListRE the new wording", c.lists, keyListsWanted))
	}
	sort.Strings(c.fails)
	for _, f := range c.fails {
		t.Error(f)
	}

	// What no rule looked at: code the reader has to take on trust.
	if testing.Verbose() {
		n := 0
		for _, d := range docs {
			for _, sp := range d.spans {
				if !sp.used {
					n++
					t.Logf("assumption: %s:%d: `%s`", sp.file, sp.line, sp.text)
				}
			}
		}
		t.Logf("%d code spans were not checked (above), nor is any prose: defaults, limits and behaviour are assumptions", n)
	}
	var kinds []string
	for k, n := range c.checked {
		kinds = append(kinds, fmt.Sprintf("%d %s", n, k))
	}
	sort.Strings(kinds)
	t.Logf("checked %s in %d documents", strings.Join(kinds, ", "), len(docs))
}

// TestDocsCheckFindsMistakes feeds the check a page with one mistake of each kind beside its correct form.
func TestDocsCheckFindsMistakes(t *testing.T) {
	const fence = "```"
	page := strings.Join([]string{
		"Run `daleq sumbit --wait -- make`, or `daleq submit --wiat --force -- make --not-ours`.",
		"Clusters: `daleq cluster jion HOST` and `daleq cluster join HOST TOKEN --ca FP`.",
		"`--idle-timout 5` is wrong and `--idle-timeout 5` is right; `--watch` is another program's.",
		"",
		"Call `daleq_submit {\"cmd\": \"make\", \"cwdd\": \"/x\", \"locks\": [{\"name\": \"n\"}]}`, then",
		"`{\"wait_secs\": 1}` or `{\"wait_sec\": 1}`. There is no daleq_sumbit tool, and daleq_wait exists.",
		"",
		"Options: `timeout_secs: 5`, `timeout_sec: 5`. Fields: `stops_att`, `stops_at`. MCP `heer`, MCP `here`.",
		"Set DALEQ_HOOKS=off or DALEQ_HOOK=off; a slot's id is in `DALEQ_SLOT_PHONES`. `XDG_STATE_HOMES` is not read.",
		"Run `/daleq-setup` or `/daleq-nothing`; see `scripts/dist.sh` and `scripts/none.sh`.",
		"",
		"The table `[defaults]` (`kind`, `wieght`) is set per project, as is `[defaults] keep_awaik = false`.",
		"Its keys are `cmd`, `dir`, `fail_onn` and `kind`.",
		"Every key is optional: `cpu_budget`, `io_slotz`, `retain_days`.",
		"",
		"[good](README.md#quick-start) [good doc](docs/install.md#updating-on-windows) [bad anchor](README.md#no-such-heading) [bad file](nofile.md)",
		"",
		fence + "toml",
		"[tasks.t]",
		"cmd = \"x\"",
		"readyon = \"y\"",
		fence,
		"",
		fence + "toml",
		"# ~/.other/config.toml",
		"[servers.x]",
		"anything = 1",
		fence,
		"",
		fence + "json",
		"{\"plugins\": {\"shell\": {\"phones\": {\"slots\": [\"a\"], \"heal_timeout_secs\": 3}}}, \"cpu_budjet\": 2}",
		fence,
		"",
		fence + "bash",
		"daleq logs ID --tial 5 --follow    # any daleq command; --grepp, --grep",
		"daleq run test -- -run TestFoo",
		"daleq submit [flags] -- CMD...",
		"    --kind cpu|io  --wieght N  --weight N",
		fence,
		"",
		fence,
		" agents ──▶ daleq daemon ──▶ daleq supervise <id>",
		fence,
	}, "\n")
	c := newDocsCheck(gatherFacts(t))
	c.doc(parseDoc("README.md", page, false))
	c.links("README.md", page)
	got := strings.Join(c.fails, "\n")
	for _, want := range []string{
		"no command sumbit", "no flag --wiat", "has no jion", "`--idle-timout`", "no argument cwdd", "no argument wait_secs",
		"daleq_sumbit", "argument timeout_secs", "`stops_att`", "MCP `heer`", "DALEQ_HOOKS", "XDG_STATE_HOMES",
		"commands/daleq-nothing.md", "`scripts/none.sh`", "(`wieght`)", "keep_awaik", "names fail_onn", "names io_slotz",
		"#no-such-heading", "nofile.md: no such file", "readyon", "heal_timeout_secs", "no key cpu_budjet",
		"--tial", "`--grepp`", "`--wieght`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the check missed %q", want)
		}
	}
	if len(c.fails) != 28 {
		t.Errorf("%d failures, want 28 (one per mistake; two are also in a key list):\n%s", len(c.fails), got)
	}
	if c.lists != 2 {
		t.Errorf("found %d key lists, want 2", c.lists)
	}
}
