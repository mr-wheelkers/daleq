// Package projinit prepares a project for daleq (`daleq init`): a starter .daleq.toml with the tasks it can find, a
// marked daleq section in CLAUDE.md, .daleq.local.toml in .gitignore, and Claude Code's side, which is the daleq
// plugin enabled for the project in .claude/settings.json (so everyone who opens it gets the hooks, the skill, the
// MCP server and the job events monitor), or with NoPlugin the hooks (PreToolUse and Stop, as hooks/hooks.json has
// them), the skill and the MCP server written into the project itself. The monitor comes only with the plugin.
//
// It never overwrites what a person wrote: an existing .daleq.toml is kept, CLAUDE.md only changes between its
// daleq markers, and JSON settings keep their other keys in their order. Running it again changes nothing.
package projinit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/project"
	"github.com/mr-wheelkers/daleq/skills"
)

const (
	// Marketplace and Repo name the daleq plugin's marketplace, as `claude plugin marketplace add` records it.
	Marketplace = "daleq"
	Repo        = "mr-wheelkers/daleq"
	// HookCmd is the hook command the plugin runs (hooks/hooks.json); `exit $LASTEXITCODE` makes it work from
	// PowerShell too, and is a plain `exit` in sh.
	HookCmd = "daleq hook pretooluse; exit $LASTEXITCODE"
	// HookMatcher is the tools it runs for: the shells, and the file tools the test guard reads ([guard] in
	// .daleq.toml). MultiEdit is for Claude Code versions that still have it.
	HookMatcher = "^(Bash|PowerShell|Edit|Write|MultiEdit|NotebookEdit)$"
	// oldHookMatcher is what daleq init wrote before the test guard: the shells only.
	oldHookMatcher = "^(Bash|PowerShell)$"
	// StopHookCmd is the plugin's Stop hook, the verify gate: it does nothing until .daleq.toml has [verify] tasks.
	StopHookCmd = "daleq hook stop; exit $LASTEXITCODE"

	beginMark = "<!-- daleq:begin -->"
	endMark   = "<!-- daleq:end -->"
)

// ClaudeSection is what CLAUDE.md gets between the daleq markers.
const ClaudeSection = `## daleq

Run long or waiting commands (builds, test suites, installs, dev servers, polling: anything that may take over a
minute) through daleq instead of Bash: the daleq_submit MCP tool, then daleq_wait; or ` + "`daleq run NAME`" + ` for
this project's tasks (` + "`daleq tasks`" + ` lists them, from .daleq.toml). The daleq skill has the details.`

// Options says what Plan looks at and what it leaves out.
type Options struct {
	Dir        string // a directory of the project (its git root is used)
	NoPlugin   bool   // write the hook, the skill and the MCP server into the project instead of enabling the plugin
	NoClaudeMD bool
	NoToml     bool
	UserDir    string // the user's Claude Code directory (default ~/.claude), read to avoid a second hook
}

// Change is one file Plan would touch, or chose not to.
type Change struct {
	Path   string `json:"path"`   // relative to the project root, with forward slashes
	Action string `json:"action"` // created, updated, unchanged or skipped
	What   string `json:"what"`
	Reason string `json:"reason,omitempty"` // why it is unchanged or skipped

	content []byte
}

// Result is the whole plan.
type Result struct {
	Root    string   `json:"root"`
	DryRun  bool     `json:"dry_run"`
	Changes []Change `json:"changes"`
	Tasks   []string `json:"tasks,omitempty"` // the tasks a new .daleq.toml defines
	Notes   []string `json:"notes,omitempty"` // things for the user to do or know
}

// Changed reports whether the plan writes anything.
func (r Result) Changed() bool {
	for _, c := range r.Changes {
		if c.Action == "created" || c.Action == "updated" {
			return true
		}
	}
	return false
}

// Plan works out what init would change, without writing anything.
func Plan(opt Options) (Result, error) {
	dir, err := filepath.Abs(opt.Dir)
	if err != nil {
		return Result{}, err
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return Result{}, fmt.Errorf("%s is not a directory", dir)
	}
	root, isGit := gitRoot(dir)
	res := Result{Root: root, Changes: []Change{}}
	if opt.UserDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			opt.UserDir = filepath.Join(home, ".claude")
		}
	}
	if !opt.NoToml {
		c, tasks := tomlChange(root)
		res.Changes = append(res.Changes, c)
		res.Tasks = tasks
	}
	if isGit {
		res.Changes = append(res.Changes, gitignoreChange(root))
	}
	if !opt.NoClaudeMD {
		c, err := claudeMDChange(root)
		if err != nil {
			return res, err
		}
		res.Changes = append(res.Changes, c)
	}
	if err := claudeChanges(root, opt, &res); err != nil {
		return res, err
	}
	if _, err := exec.LookPath("daleq"); err != nil {
		res.Notes = append(res.Notes, "daleq is not on PATH: the hook and the MCP server call it by name. Install it "+
			"(/daleq-setup in Claude Code) or put its folder on PATH")
	}
	return res, nil
}

// Write applies the plan's created and updated files.
func Write(res Result) error {
	for _, c := range res.Changes {
		if c.Action != "created" && c.Action != "updated" {
			continue
		}
		p := filepath.Join(res.Root, filepath.FromSlash(c.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		tmp := p + ".daleq-init.tmp"
		if err := os.WriteFile(tmp, c.content, 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

func gitRoot(dir string) (string, bool) {
	out, err := proc.Hidden(exec.Command("git", "-c", "core.fsmonitor=false", "-C", dir, "rev-parse", "--show-toplevel")).Output()
	if err != nil {
		return dir, false
	}
	return filepath.Clean(strings.TrimSpace(string(out))), true
}

func readFile(root, rel string) ([]byte, bool, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// change compares new content with the file's and names the action.
func change(root, rel, what string, content []byte) Change {
	old, exists, _ := readFile(root, rel)
	c := Change{Path: rel, What: what, content: content}
	switch {
	case !exists:
		c.Action = "created"
	case bytes.Equal(old, content):
		c.Action, c.Reason = "unchanged", "already set up"
	default:
		c.Action = "updated"
	}
	return c
}

func tomlChange(root string) (Change, []string) {
	if _, exists, _ := readFile(root, project.File); exists {
		return Change{Path: project.File, Action: "unchanged", What: "project tasks and settings",
			Reason: "it exists; init never rewrites it"}, nil
	}
	tasks, requires := detectTasks(root)
	content := starterToml(tasks, requires)
	names := make([]string, len(tasks))
	for i, t := range tasks {
		names[i] = t.name
	}
	what := "project tasks and settings"
	if len(names) > 0 {
		what = "tasks " + strings.Join(names, ", ")
	}
	return Change{Path: project.File, Action: "created", What: what, content: content}, names
}

func gitignoreChange(root string) Change {
	const rel = ".gitignore"
	what := project.LocalFile + " (this machine's own settings) ignored by git"
	err := proc.Hidden(exec.Command("git", "-c", "core.fsmonitor=false", "-C", root, "check-ignore", "-q", project.LocalFile)).Run()
	if err == nil {
		return Change{Path: rel, Action: "unchanged", What: what, Reason: "already ignored"}
	}
	old, _, _ := readFile(root, rel)
	s := string(old)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if s != "" {
		s += "\n"
	}
	s += "# daleq: this machine's own settings, never committed\n" + project.LocalFile + "\n"
	return change(root, rel, what, []byte(s))
}

func claudeMDChange(root string) (Change, error) {
	rel := "CLAUDE.md"
	if _, ok, _ := readFile(root, rel); !ok {
		if _, ok, _ := readFile(root, ".claude/CLAUDE.md"); ok {
			rel = ".claude/CLAUDE.md"
		}
	}
	old, _, err := readFile(root, rel)
	if err != nil {
		return Change{}, err
	}
	block := beginMark + "\n" + ClaudeSection + "\n" + endMark
	s := string(old)
	nl := "\n"
	if strings.Contains(s, "\r\n") {
		nl = "\r\n"
		block = strings.ReplaceAll(block, "\n", "\r\n")
	}
	if i := strings.Index(s, beginMark); i >= 0 {
		j := strings.Index(s[i:], endMark)
		if j < 0 {
			return Change{}, fmt.Errorf("%s has %s without %s: fix or remove the daleq section first", rel, beginMark, endMark)
		}
		s = s[:i] + block + s[i+j+len(endMark):]
	} else {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += nl
		}
		if s != "" {
			s += nl
		}
		s += block + nl
	}
	return change(root, rel, "the daleq section (between its markers)", []byte(s)), nil
}

// setup is where daleq already reaches Claude Code: a hand-written hook (stop: its Stop hook too), or the plugin
// enabled.
type setup struct{ hook, stop, plugin bool }

func scanSettings(dir string) (setup, *object) {
	var s setup
	var main *object
	for _, f := range []string{"settings.json", "settings.local.json"} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		o, err := parseObject(data)
		if err != nil {
			continue
		}
		if f == "settings.json" {
			main = o
		}
		if h, ok := o.get("hooks"); ok && strings.Contains(string(encode(h)), "daleq hook") {
			s.hook = true
			s.stop = s.stop || strings.Contains(string(encode(h)), "daleq hook stop")
		}
		if pluginEnabled(o) != "" {
			s.plugin = true
		}
	}
	return s, main
}

// pluginEnabled returns the enabledPlugins key of the daleq plugin when it is on.
func pluginEnabled(o *object) string {
	ep, ok := o.get("enabledPlugins")
	if !ok {
		return ""
	}
	e, ok := ep.(*object)
	if !ok {
		return ""
	}
	for _, k := range e.keys {
		if strings.HasPrefix(k, "daleq@") && e.vals[k] == true {
			return k
		}
	}
	return ""
}

func claudeChanges(root string, opt Options, res *Result) error {
	user, _ := scanSettings(opt.UserDir)
	proj, _ := scanSettings(filepath.Join(root, ".claude"))
	const rel = ".claude/settings.json"
	old, _, err := readFile(root, rel)
	if err != nil {
		return err
	}
	settings, err := parseObject(old)
	if err != nil {
		return fmt.Errorf("%s: %v (fix it, then run daleq init again)", rel, err)
	}
	mcpRel := ".mcp.json"
	mcpOld, _, err := readFile(root, mcpRel)
	if err != nil {
		return err
	}
	mcp, err := parseObject(mcpOld)
	if err != nil {
		return fmt.Errorf("%s: %v", mcpRel, err)
	}
	servers, err := mcp.child("mcpServers")
	if err != nil {
		return fmt.Errorf("%s: %v", mcpRel, err)
	}
	_, projMCP := servers.get("daleq")

	if !opt.NoPlugin {
		edited := false
		if pluginEnabled(settings) == "" {
			name, err := marketplace(settings)
			if err != nil {
				return fmt.Errorf("%s: %v", rel, err)
			}
			ep, err := settings.child("enabledPlugins")
			if err != nil {
				return fmt.Errorf("%s: %v", rel, err)
			}
			ep.set("daleq@"+name, true)
			edited = true
		}
		res.Changes = append(res.Changes, settingsChange(root, rel, old, settings, edited,
			"the daleq plugin (hooks, skill, MCP server, job events monitor) enabled for this project, from the "+Repo+" marketplace"))
		if user.hook {
			res.Notes = append(res.Notes, filepath.Join(opt.UserDir, "settings.json")+" runs `daleq hook` itself: "+
				"with the plugin it runs twice. Remove it there; the plugin carries the hook")
		}
		if proj.hook {
			res.Notes = append(res.Notes, ".claude/settings.json (or settings.local.json) runs `daleq hook` itself: "+
				"with the plugin it runs twice. Remove that hook; the plugin carries it")
		}
		if projMCP {
			res.Notes = append(res.Notes, ".mcp.json registers a daleq MCP server and the plugin brings another: "+
				"remove the one in .mcp.json")
		}
		if res.Changed() {
			res.Notes = append(res.Notes, "commit the new files. Claude Code asks each person who trusts this "+
				"folder to install the daleq plugin; restart Claude Code here to load it")
		}
		return nil
	}

	// Without the plugin: the hook, the skill and the MCP server live in the project.
	edited := false
	// The hook an older daleq init wrote ran for the shells only: it gets today's matcher.
	widened := !user.plugin && !proj.plugin && proj.hook && widenHook(settings)
	switch {
	case user.plugin || proj.plugin:
		res.Changes = append(res.Changes, Change{Path: rel, Action: "skipped", What: "the daleq hook",
			Reason: "the daleq plugin is enabled and brings it"})
	case proj.hook && (widened || (!proj.stop && !user.stop)):
		// A project set up by an older daleq init: its hook ran for the shells only, or it has the first hook
		// and not the Stop hook.
		var what []string
		if widened {
			what = append(what, "the daleq hook also for Edit, Write, MultiEdit and NotebookEdit (the test guard reads them)")
		}
		if !proj.stop && !user.stop {
			if err := addStopHook(settings); err != nil {
				return fmt.Errorf("%s: %v", rel, err)
			}
			what = append(what, "the daleq Stop hook (verify gate; off until .daleq.toml has [verify] tasks)")
		}
		edited = true
		res.Changes = append(res.Changes, settingsChange(root, rel, old, settings, edited, strings.Join(what, "; ")))
	case user.hook || proj.hook:
		res.Changes = append(res.Changes, Change{Path: rel, Action: "skipped", What: "the daleq hook",
			Reason: "a daleq hook is already set up (in your user or project settings)"})
	default:
		if err := addHook(settings); err != nil {
			return fmt.Errorf("%s: %v", rel, err)
		}
		if err := addStopHook(settings); err != nil {
			return fmt.Errorf("%s: %v", rel, err)
		}
		edited = true
		res.Changes = append(res.Changes, settingsChange(root, rel, old, settings, edited,
			"the daleq hooks (PreToolUse on Bash, PowerShell and the file tools; Stop, the verify gate)"))
	}
	const skillRel = ".claude/skills/daleq/SKILL.md"
	if user.plugin || proj.plugin {
		res.Changes = append(res.Changes, Change{Path: skillRel, Action: "skipped", What: "the daleq skill",
			Reason: "the daleq plugin is enabled and brings it"})
	} else {
		res.Changes = append(res.Changes, change(root, skillRel, "the daleq skill", []byte(skills.Daleq)))
	}
	switch {
	case projMCP:
		res.Changes = append(res.Changes, Change{Path: mcpRel, Action: "unchanged", What: "the daleq MCP server",
			Reason: "already registered"})
	case user.plugin || proj.plugin:
		res.Changes = append(res.Changes, Change{Path: mcpRel, Action: "skipped", What: "the daleq MCP server",
			Reason: "the daleq plugin is enabled and brings it"})
	default:
		servers.set("daleq", &object{keys: []string{"command", "args"},
			vals: map[string]any{"command": "daleq", "args": []any{"mcp"}}})
		c := change(root, mcpRel, "the daleq MCP server", encode(mcp))
		res.Changes = append(res.Changes, c)
	}
	if res.Changed() {
		res.Notes = append(res.Notes, "commit the new files. Claude Code asks once before it starts the project's "+
			"MCP servers; restart Claude Code here to load the hooks, the skill and the MCP server. After a daleq "+
			"update, daleq init --no-plugin refreshes the copied skill")
	}
	return nil
}

// settingsChange reports .claude/settings.json: an edited object is written out, an untouched file stays as it is.
func settingsChange(root, rel string, old []byte, o *object, edited bool, what string) Change {
	if !edited {
		return Change{Path: rel, Action: "unchanged", What: what, Reason: "already set up"}
	}
	c := change(root, rel, what, encode(o))
	if len(old) == 0 {
		c.Action = "created"
	}
	return c
}

// marketplace returns the name under which settings know the daleq marketplace, adding it when they don't.
func marketplace(settings *object) (string, error) {
	mk, err := settings.child("extraKnownMarketplaces")
	if err != nil {
		return "", err
	}
	for _, k := range mk.keys {
		if m, ok := mk.vals[k].(*object); ok {
			if src, ok := m.vals["source"].(*object); ok && src.vals["repo"] == Repo {
				return k, nil
			}
		}
	}
	if _, taken := mk.get(Marketplace); taken {
		return "", fmt.Errorf("extraKnownMarketplaces has a %q that is not %s", Marketplace, Repo)
	}
	src := &object{keys: []string{"source", "repo"}, vals: map[string]any{"source": "github", "repo": Repo}}
	mk.set(Marketplace, &object{keys: []string{"source"}, vals: map[string]any{"source": src}})
	return Marketplace, nil
}

func addHook(settings *object) error {
	hooks, err := settings.child("hooks")
	if err != nil {
		return err
	}
	pre, _ := hooks.get("PreToolUse")
	list, ok := pre.([]any)
	if pre != nil && !ok {
		return fmt.Errorf("hooks.PreToolUse is not a list")
	}
	hook := &object{keys: []string{"type", "command", "timeout", "onFailure"}, vals: map[string]any{
		"type": "command", "command": HookCmd, "timeout": json.Number("10"), "onFailure": "continue"}}
	entry := &object{keys: []string{"matcher", "hooks"}, vals: map[string]any{
		"matcher": HookMatcher, "hooks": []any{hook}}}
	hooks.set("PreToolUse", append(list, entry))
	return nil
}

// widenHook gives the hook an older daleq init wrote (HookCmd for oldHookMatcher) today's matcher, and reports
// whether it changed anything. A hook with another matcher or command is somebody's own and stays as it is.
func widenHook(settings *object) bool {
	h, ok := settings.get("hooks")
	hooks, isObj := h.(*object)
	if !ok || !isObj {
		return false
	}
	pre, _ := hooks.get("PreToolUse")
	list, _ := pre.([]any)
	changed := false
	for _, e := range list {
		entry, ok := e.(*object)
		if !ok || entry.vals["matcher"] != oldHookMatcher {
			continue
		}
		cmds, _ := entry.vals["hooks"].([]any)
		for _, c := range cmds {
			if cmd, ok := c.(*object); ok && cmd.vals["command"] == HookCmd {
				entry.set("matcher", HookMatcher)
				changed = true
				break
			}
		}
	}
	return changed
}

// addStopHook registers the verify gate as hooks/hooks.json does. Stop takes no matcher.
func addStopHook(settings *object) error {
	hooks, err := settings.child("hooks")
	if err != nil {
		return err
	}
	stop, _ := hooks.get("Stop")
	list, ok := stop.([]any)
	if stop != nil && !ok {
		return fmt.Errorf("hooks.Stop is not a list")
	}
	hook := &object{keys: []string{"type", "command", "timeout"}, vals: map[string]any{
		"type": "command", "command": StopHookCmd, "timeout": json.Number("300")}}
	entry := &object{keys: []string{"hooks"}, vals: map[string]any{"hooks": []any{hook}}}
	hooks.set("Stop", append(list, entry))
	return nil
}

// task is one detected task.
type task struct{ name, cmd, about string }

var (
	goVersion   = regexp.MustCompile(`(?m)^go\s+(\d+\.\d+)`)
	makeTarget  = regexp.MustCompile(`(?m)^([A-Za-z][A-Za-z0-9_-]*)\s*:([^=]|$)`)
	wantedNames = []string{"build", "test", "vet", "lint", "check", "typecheck"}
)

// detectTasks finds the usual build and test commands: Makefile targets first (the project's own entry points),
// then what the language's files suggest.
func detectTasks(root string) ([]task, map[string]string) {
	found := map[string]task{}
	add := func(t task) {
		if _, ok := found[t.name]; !ok {
			found[t.name] = t
		}
	}
	requires := map[string]string{}
	for _, f := range []string{"Makefile", "makefile", "GNUmakefile"} {
		data, _, _ := readFile(root, f)
		if data == nil {
			continue
		}
		targets := map[string]bool{}
		for _, m := range makeTarget.FindAllStringSubmatch(string(data), -1) {
			targets[m[1]] = true
		}
		for _, n := range wantedNames {
			if targets[n] {
				add(task{n, "make " + n, "make " + n})
			}
		}
		break
	}
	if data, _, _ := readFile(root, "go.mod"); data != nil {
		add(task{"test", "go test ./...", "Go tests"})
		add(task{"vet", "go vet ./...", "go vet"})
		if m := goVersion.FindSubmatch(data); m != nil {
			requires["go"] = ">=" + string(m[1])
		}
	}
	if data, _, _ := readFile(root, "package.json"); data != nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(data, &pkg) == nil {
			pm := "npm"
			for lock, name := range map[string]string{"pnpm-lock.yaml": "pnpm", "yarn.lock": "yarn", "bun.lockb": "bun", "bun.lock": "bun"} {
				if _, ok, _ := readFile(root, lock); ok {
					pm = name
				}
			}
			for _, n := range wantedNames {
				if _, ok := pkg.Scripts[n]; ok {
					add(task{n, pm + " run " + n, "the package's " + n + " script"})
				}
			}
		}
	}
	if _, ok, _ := readFile(root, "Cargo.toml"); ok {
		add(task{"build", "cargo build", "cargo build"})
		add(task{"test", "cargo test", "Rust tests"})
	}
	pytest := false
	if data, _, _ := readFile(root, "pyproject.toml"); data != nil && bytes.Contains(data, []byte("pytest")) {
		pytest = true
	}
	for _, f := range []string{"pytest.ini", "conftest.py", "tox.ini"} {
		if _, ok, _ := readFile(root, f); ok {
			pytest = true
		}
	}
	if pytest {
		add(task{"test", "python3 -m pytest", "Python tests"})
	}
	var out []task
	for _, n := range wantedNames {
		if t, ok := found[n]; ok {
			out = append(out, t)
		}
	}
	return out, requires
}

func starterToml(tasks []task, requires map[string]string) []byte {
	var b strings.Builder
	b.WriteString("# daleq's settings for this project. `daleq tasks` lists the tasks, `daleq run NAME` runs one.\n")
	b.WriteString("# Written by `daleq init` from what it found here: edit freely. Keys: the Tasks paragraph of https://github.com/" + Repo + "#use\n")
	b.WriteString("# A result is reused until anything in the tree changes. A task can name the files it depends on instead:\n" +
		"#   reuse_on = [\"**/*.go\", \"go.mod\", \"go.sum\"]   (every file its command reads: a missed one gives a stale result)\n")
	if len(requires) > 0 {
		b.WriteString("\n[requires]\n")
		names := make([]string, 0, len(requires))
		for k := range requires {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(&b, "%s = %q\n", k, requires[k])
		}
	}
	for _, t := range tasks {
		fmt.Fprintf(&b, "\n[tasks.%s]\ncmd = %q\ndescription = %q\n", t.name, t.cmd, t.about)
	}
	if len(tasks) == 0 {
		b.WriteString("\n# No build or test commands found. Add tasks like this one:\n" +
			"# [tasks.test]\n# cmd = \"make test\"\n# description = \"all tests\"\n")
	}
	// The verify gate is the project's decision, so it comes commented out.
	var gate []string
	for _, t := range tasks {
		if t.name == "test" || t.name == "lint" {
			gate = append(gate, strconv.Quote(t.name))
		}
	}
	if len(gate) > 0 {
		b.WriteString("\n# Verify gate: uncomment, and Claude Code may not stop while one of these tasks fails.\n" +
			"# [verify]\n# tasks = [" + strings.Join(gate, ", ") + "]\n")
	}
	return []byte(b.String())
}
