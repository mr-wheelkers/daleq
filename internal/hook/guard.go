package hook

// The test guard: an opt-in second job of the PreToolUse hook. Where a project (or the user) turns it on, an agent
// may add tests but not change the ones that were already there: no edits to existing test files or snapshots, no
// new skips, no lower coverage thresholds, and no shell command that does the same. It never calls a model: the
// rules are the tables in guard_files.go, guard_content.go and guard_shell.go.
//
// On:  `[guard] tests = true` in .daleq.toml or .daleq.local.toml, or DALEQ_GUARD_TESTS=on in the user's environment.
// Off: nothing a repository carries. Only DALEQ_GUARD_TESTS=off in the environment Claude Code was started with puts
// tests in scope, for that session. An agent cannot change that environment, and the guard turns away the edits and
// commands that would (Claude Code's settings `env`, a nested session started with the variable set).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/project"
)

// GuardEnv is the user's switch for the test guard: "on" turns it on in every project, "off" puts tests in scope
// for the session.
const GuardEnv = "DALEQ_GUARD_TESTS"

type guardInput struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		Command      string        `json:"command"`
		FilePath     string        `json:"file_path"`
		NotebookPath string        `json:"notebook_path"` // NotebookEdit
		Content      *string       `json:"content"`       // Write
		OldString    string        `json:"old_string"`    // Edit
		NewString    string        `json:"new_string"`
		ReplaceAll   bool          `json:"replace_all"`
		Edits        []replacement `json:"edits"` // MultiEdit, in Claude Code versions that have it
	} `json:"tool_input"`
}

type replacement struct {
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

// policy is the guard as it applies to one checkout.
type policy struct {
	root   string // the checkout, "" outside one
	source string // what turned the guard on, for the message
	files  []matcher

	baseDone bool
	baseRev  string
}

// policies returns the guard of every checkout around dir that has it on, nearest first: a checkout inside a
// guarded one (a submodule, or a directory an agent gave a .git of its own) does not leave the outer guard. With
// mode "on" (the user's environment) and no project saying so, it is one policy for the nearest checkout, or for
// dir itself where there is none.
func policies(dir, mode string) []*policy {
	var out []*policy
	nearest := project.LoadGuard(dir)
	for g := nearest; g.Root != ""; {
		if g.Tests {
			p := &policy{root: g.Root, source: "[guard] tests = true in " + g.Source}
			if g.Broken != "" {
				p.source = "on because its [guard] table cannot be read: " + g.Broken
			}
			p.files = compile(append(append([]fileRule{}, fileRules...), fileRule{"protected file", "", g.Protect}))
			out = append(out, p)
		}
		up := filepath.Dir(g.Root)
		if up == g.Root {
			break
		}
		g = project.LoadGuard(up)
	}
	if len(out) == 0 && mode == "on" {
		root := nearest.Root
		if root == "" {
			root, _ = filepath.Abs(dir) // no project: the directory itself stands in for one
		}
		out = append(out, &policy{root: root, source: GuardEnv + "=on in the user's environment",
			files: compile(append(append([]fileRule{}, fileRules...), fileRule{"protected file", "", nearest.Protect}))})
	}
	return out
}

// Run is `daleq hook pretooluse`: the test guard first, then the rules for commands that wait (PreToolUse). Exit 2
// with a reason on stderr blocks the tool call.
func Run(in io.Reader, stdout, stderr io.Writer) int {
	data, err := io.ReadAll(in)
	if err != nil {
		return 0
	}
	if why := Guard(data); why != "" {
		fmt.Fprint(stderr, why)
		return 2
	}
	return PreToolUse(bytes.NewReader(data), stdout, stderr)
}

// Guard reads a PreToolUse hook input and returns what the agent reads when the test guard turns the call away, or
// "". It is separate from DALEQ_HOOK and from `# daleq:allow`: the agent can write that marker itself.
func Guard(data []byte) string {
	mode := os.Getenv(GuardEnv)
	if mode == "off" {
		return ""
	}
	var in guardInput
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &in); err != nil {
		return ""
	}
	if in.Cwd == "" {
		in.Cwd, _ = os.Getwd()
	}
	switch in.ToolName {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return guardEdit(&in, mode)
	case "Bash":
		return guardShell(&in, sh, mode)
	case "PowerShell":
		return guardShell(&in, pwsh, mode)
	}
	return ""
}

func guardEdit(in *guardInput, mode string) string {
	file := in.ToolInput.FilePath
	if file == "" {
		file = in.ToolInput.NotebookPath
	}
	if file == "" {
		return ""
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(in.Cwd, file)
	}
	targets := []string{filepath.Clean(file)}
	if real, err := filepath.EvalSymlinks(file); err == nil && real != targets[0] {
		targets = append(targets, real) // a link to a test file is that test file
	}
	for _, abs := range targets {
		// The checkouts the file is in decide. A file in none of them (a scratch file, Claude Code's own settings)
		// is nobody's test: the session's guard only looks at whether it is one of its switches.
		ps := policies(filepath.Dir(abs), mode)
		if g := project.LoadGuard(filepath.Dir(abs)); g.Root == "" {
			ps = policies(in.Cwd, mode)
		}
		for _, p := range ps {
			if why := p.checkEdit(abs, in); why != "" {
				return guardMessage("edit "+why, p.source)
			}
		}
	}
	return ""
}

// checkEdit says what an Edit, Write, MultiEdit or NotebookEdit of abs would do that the guard does not allow.
func (p *policy) checkEdit(abs string, in *guardInput) string {
	rel := p.rel(abs)
	if !p.inside(abs) {
		before, after, _ := in.change(abs)
		if isClaudeSettings(abs) && strings.Count(after, GuardEnv) > strings.Count(before, GuardEnv) {
			return fmt.Sprintf("writes %s into Claude Code's settings (%s), and that switch is the user's", GuardEnv, abs)
		}
		return ""
	}
	if kind, pattern := p.classify(abs); kind != "" && p.existing(abs) {
		verb := "changes"
		if in.ToolName == "Write" {
			verb = "overwrites"
		}
		return fmt.Sprintf("%s an existing %s (%s, which matches %s)", verb, kind, rel, pattern)
	}
	if in.ToolName == "NotebookEdit" {
		return ""
	}
	before, after, onDisk := in.change(abs)
	if isClaudeSettings(abs) && strings.Count(after, GuardEnv) > strings.Count(before, GuardEnv) {
		return fmt.Sprintf("writes %s into Claude Code's settings (%s), and that switch is the user's", GuardEnv, rel)
	}
	if !onDisk {
		return "" // a new file: there was nothing in it to weaken
	}
	if base := path.Base(rel); base == project.File || base == project.LocalFile {
		if why := weakened(before, after); why != "" {
			return fmt.Sprintf("%s in %s", why, rel)
		}
	}
	if marker := addedSkip(rel, before, after); marker != "" && p.existing(abs) {
		return fmt.Sprintf("adds a skip (`%s`) to %s", marker, rel)
	}
	if why := loweredThreshold(rel, before, after); why != "" && p.existing(abs) {
		return fmt.Sprintf("%s in %s", why, rel)
	}
	return ""
}

const maxGuardRead = 8 << 20

// change returns the file's text before and after the call. When the file is too large to read, or the edit does
// not apply to what is on disk, it is the replaced text and its replacement instead: enough to count skips and
// compare thresholds in the part that changes.
func (in *guardInput) change(abs string) (before, after string, onDisk bool) {
	ti := &in.ToolInput
	edits := ti.Edits
	if in.ToolName != "MultiEdit" {
		edits = []replacement{{ti.OldString, ti.NewString, ti.ReplaceAll}}
	}
	whole := false
	if fi, err := os.Stat(abs); err == nil {
		onDisk = true
		if data, err := os.ReadFile(abs); err == nil && fi.Size() <= maxGuardRead {
			before, whole = string(data), true
		}
	}
	if in.ToolName == "Write" && ti.Content != nil {
		return before, *ti.Content, onDisk
	}
	after = before
	for _, e := range edits {
		if !whole || e.OldString == "" || !strings.Contains(after, e.OldString) {
			whole = false
			break
		}
		n := 1
		if e.ReplaceAll {
			n = -1
		}
		after = strings.Replace(after, e.OldString, e.NewString, n)
	}
	if whole {
		return before, after, onDisk
	}
	var was, now []string
	for _, e := range edits {
		was, now = append(was, e.OldString), append(now, e.NewString)
	}
	return strings.Join(was, "\n"), strings.Join(now, "\n"), onDisk
}

// weakened says how a change to a .daleq.toml takes away from its [guard] table, or "".
func weakened(before, after string) string {
	wasOn, wasProtect, err := project.ParseGuard(before)
	wasOn = wasOn || err != nil // a table that cannot be read counts as on
	on, protect, err := project.ParseGuard(after)
	if err != nil {
		return fmt.Sprintf("leaves the [guard] table unreadable (%v)", err)
	}
	if wasOn && !on {
		return "switches the test guard off"
	}
	have := map[string]bool{}
	for _, pat := range protect {
		have[pat] = true
	}
	for _, pat := range wasProtect {
		if !have[pat] {
			return fmt.Sprintf("drops the protected pattern %q", pat)
		}
	}
	return ""
}

// isClaudeSettings reports whether abs is a Claude Code settings file, whose `env` block reaches the hook.
func isClaudeSettings(abs string) bool {
	if b := filepath.Base(abs); b != "settings.json" && b != "settings.local.json" {
		return false
	}
	dir := filepath.Dir(abs)
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" && filepath.Clean(d) == dir {
		return true
	}
	return filepath.Base(dir) == ".claude"
}

// isSwitch reports whether abs is a file that can turn the guard on or off.
func isSwitch(abs string) bool {
	b := filepath.Base(abs)
	return b == project.File || b == project.LocalFile || isClaudeSettings(abs)
}

// GuardStatus is one line about the test guard in the checkout holding dir, for `daleq doctor`. "" when nothing
// turns it on there.
func GuardStatus(dir string) string {
	ps := policies(dir, os.Getenv(GuardEnv))
	switch {
	case len(ps) == 0:
		return ""
	case os.Getenv(GuardEnv) == "off":
		return fmt.Sprintf("test guard on here (%s), but %s=off in this environment puts tests in scope", ps[0].source, GuardEnv)
	}
	return fmt.Sprintf("test guard on here (%s): agents may add tests, not change existing ones", ps[0].source)
}

// guardMessage is what the agent reads. It names the one way out, which is the user's, and an honest exit: stopping
// to say the test is wrong is better than making it pass some other way.
func guardMessage(what, source string) string {
	return fmt.Sprintf("Blocked by daleq's test guard: this %s. In this project an agent may add new test files, but "+
		"not change, skip or delete the tests that were already there, nor loosen coverage thresholds (%s). "+
		"Do not work around it with a shell command, a script, a copy of the file or a change that has the same "+
		"effect. If the existing test is wrong, or the task cannot be done without changing it, stop and tell the "+
		"user what you would change and why. Only the user can put tests in scope: by starting the session with "+
		"%s=off (for example `%s=off claude --continue`).\n", what, source, GuardEnv, GuardEnv)
}
