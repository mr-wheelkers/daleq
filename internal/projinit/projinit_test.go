package projinit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/project"
)

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gitProject(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	dir, _ = filepath.EvalSymlinks(dir)
	return dir
}

func run(t *testing.T, opt Options) Result {
	t.Helper()
	res, err := Plan(opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(res); err != nil {
		t.Fatal(err)
	}
	return res
}

func actions(res Result) map[string]string {
	m := map[string]string{}
	for _, c := range res.Changes {
		m[c.Path] = c.Action
	}
	return m
}

func TestInitSetsUpAProjectAndIsIdempotent(t *testing.T) {
	dir := gitProject(t)
	writeFile(t, filepath.Join(dir, "go.mod"), "module x\n\ngo 1.23.4\n")
	writeFile(t, filepath.Join(dir, "Makefile"), "build:\n\tgo build\nVAR := 1\ntest: build\n\tgo test ./...\n")
	writeFile(t, filepath.Join(dir, "CLAUDE.md"), "# Notes\n\nkeep this")
	opt := Options{Dir: filepath.Join(dir), UserDir: t.TempDir()}
	res := run(t, opt)
	want := map[string]string{".daleq.toml": "created", ".gitignore": "created", "CLAUDE.md": "updated", ".claude/settings.json": "created"}
	for p, a := range want {
		if actions(res)[p] != a {
			t.Errorf("%s: %s, want %s (%+v)", p, actions(res)[p], a, res.Changes)
		}
	}
	tasks, err := project.Tasks(dir)
	if err != nil {
		t.Fatalf("the starter .daleq.toml must load: %v", err)
	}
	var names []string
	for _, tk := range tasks {
		names = append(names, tk.Name+"="+tk.Cmd)
	}
	if got := strings.Join(names, " "); got != "build=make build test=make test vet=go vet ./..." {
		t.Fatalf("tasks: %s", got)
	}
	if s := read(t, filepath.Join(dir, project.File)); !strings.Contains(s, `go = ">=1.23"`) {
		t.Fatalf("requires: %s", s)
	}
	// The verify gate is offered, not turned on.
	if s := read(t, filepath.Join(dir, project.File)); !strings.Contains(s, "# [verify]\n# tasks = [\"test\"]\n") {
		t.Fatalf("verify hint: %s", s)
	}
	if _, gate, err := project.Verify(dir); err != nil || len(gate) != 0 {
		t.Fatalf("init turned the verify gate on: %v %v", gate, err)
	}
	md := read(t, filepath.Join(dir, "CLAUDE.md"))
	if !strings.HasPrefix(md, "# Notes\n\nkeep this\n\n"+beginMark) || strings.Count(md, beginMark) != 1 {
		t.Fatalf("CLAUDE.md: %q", md)
	}
	if s := read(t, filepath.Join(dir, ".claude", "settings.json")); !strings.Contains(s, `"daleq@daleq": true`) || !strings.Contains(s, `"repo": "mr-wheelkers/daleq"`) {
		t.Fatalf("settings: %s", s)
	}

	again := run(t, opt)
	if again.Changed() {
		t.Fatalf("a second run changes nothing: %+v", again.Changes)
	}
}

func TestInitKeepsWhatPeopleWrote(t *testing.T) {
	dir := gitProject(t)
	writeFile(t, filepath.Join(dir, project.File), "[tasks.mine]\ncmd = \"true\"\n")
	writeFile(t, filepath.Join(dir, "CLAUDE.md"), "top\n"+beginMark+"\nold text\n"+endMark+"\nbottom\n")
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"permissions": {"allow": ["Bash(ls:*)"]}, "model": "x"}`)
	res := run(t, Options{Dir: dir, UserDir: t.TempDir()})
	if actions(res)[project.File] != "unchanged" || read(t, filepath.Join(dir, project.File)) != "[tasks.mine]\ncmd = \"true\"\n" {
		t.Fatal("an existing .daleq.toml is never rewritten")
	}
	md := read(t, filepath.Join(dir, "CLAUDE.md"))
	if !strings.HasPrefix(md, "top\n"+beginMark+"\n## daleq") || !strings.HasSuffix(md, endMark+"\nbottom\n") || strings.Contains(md, "old text") {
		t.Fatalf("only the section between the markers changes: %q", md)
	}
	s := read(t, filepath.Join(dir, ".claude", "settings.json"))
	if i, j := strings.Index(s, `"permissions"`), strings.Index(s, `"model"`); i < 0 || j < i || !strings.Contains(s, `"Bash(ls:*)"`) {
		t.Fatalf("other settings keep their keys and order: %s", s)
	}
	if !strings.Contains(s, `"daleq@daleq": true`) {
		t.Fatalf("plugin not enabled: %s", s)
	}
}

func TestDryRunWritesNothingAndBrokenSettingsStop(t *testing.T) {
	dir := gitProject(t)
	res, err := Plan(Options{Dir: dir, UserDir: t.TempDir()})
	if err != nil || !res.Changed() {
		t.Fatalf("%v %+v", err, res)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 { // .git only
		t.Fatalf("Plan wrote files: %v", entries)
	}
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), "{not json")
	if _, err := Plan(Options{Dir: dir, UserDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "settings.json") {
		t.Fatalf("broken settings must stop init, not be overwritten: %v", err)
	}
}

func TestPluginNotesAHandWrittenHook(t *testing.T) {
	dir := gitProject(t)
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "settings.json"), `{"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "daleq hook pretooluse"}]}]}}`)
	res := run(t, Options{Dir: dir, UserDir: user})
	if !strings.Contains(strings.Join(res.Notes, "\n"), "runs twice") {
		t.Fatalf("notes %q", res.Notes)
	}
}

func TestNoPluginWritesHookSkillAndMCP(t *testing.T) {
	dir := gitProject(t)
	writeFile(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers": {"other": {"command": "x"}}}`)
	res := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()})
	a := actions(res)
	if a[".claude/settings.json"] != "created" || a[".claude/skills/daleq/SKILL.md"] != "created" || a[".mcp.json"] != "updated" {
		t.Fatalf("%+v", res.Changes)
	}
	s := read(t, filepath.Join(dir, ".claude", "settings.json"))
	if !strings.Contains(s, HookCmd) || !strings.Contains(s, `"timeout": 10`) {
		t.Fatalf("hook: %s", s)
	}
	if !strings.Contains(s, StopHookCmd) || !strings.Contains(s, `"timeout": 300`) {
		t.Fatalf("stop hook: %s", s)
	}
	// The project gets the hooks exactly as the plugin registers them.
	var written, plugin struct{ Hooks any }
	if err := json.Unmarshal([]byte(s), &written); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join("..", "..", "hooks", "hooks.json"))), &plugin); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(written.Hooks, plugin.Hooks) {
		t.Fatalf("init writes %v, the plugin has %v", written.Hooks, plugin.Hooks)
	}
	m := read(t, filepath.Join(dir, ".mcp.json"))
	if !strings.Contains(m, `"other"`) || !strings.Contains(m, `"daleq"`) || strings.Index(m, `"other"`) > strings.Index(m, `"daleq"`) {
		t.Fatalf("mcp: %s", m)
	}
	if again := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()}); again.Changed() {
		t.Fatalf("second run: %+v", again.Changes)
	}

	// With a hook already in the user's settings, the project gets no second one.
	dir2 := gitProject(t)
	user := t.TempDir()
	writeFile(t, filepath.Join(user, "settings.json"), `{"hooks": {"PreToolUse": [{"hooks": [{"command": "daleq hook pretooluse"}]}]}}`)
	res = run(t, Options{Dir: dir2, NoPlugin: true, UserDir: user})
	if actions(res)[".claude/settings.json"] != "skipped" {
		t.Fatalf("%+v", res.Changes)
	}
}

// A project that an older daleq init gave the first hook gets the Stop hook added, once.
func TestNoPluginAddsTheStopHookToAnOlderSetup(t *testing.T) {
	dir := gitProject(t)
	const older = `{"hooks": {"PreToolUse": [{"matcher": "^(Bash|PowerShell)$", "hooks": [{"type": "command", "command": "daleq hook pretooluse; exit $LASTEXITCODE", "timeout": 10, "onFailure": "continue"}]}]}}`
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), older)
	res := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()})
	if actions(res)[".claude/settings.json"] != "updated" {
		t.Fatalf("%+v", res.Changes)
	}
	s := read(t, filepath.Join(dir, ".claude", "settings.json"))
	if strings.Count(s, "daleq hook pretooluse") != 1 || strings.Count(s, StopHookCmd) != 1 {
		t.Fatalf("settings: %s", s)
	}
	// The older hook ran for the shells only. It now runs for the file tools too, which the test guard reads:
	// the project ends up with the hooks exactly as the plugin registers them.
	if !strings.Contains(s, strconv.Quote(HookMatcher)) || strings.Contains(s, strconv.Quote(oldHookMatcher)) {
		t.Fatalf("the older hook kept its matcher: %s", s)
	}
	var written, plugin struct{ Hooks any }
	if err := json.Unmarshal([]byte(s), &written); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join("..", "..", "hooks", "hooks.json"))), &plugin); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(written.Hooks, plugin.Hooks) {
		t.Fatalf("init leaves %v, the plugin has %v", written.Hooks, plugin.Hooks)
	}
	if again := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()}); again.Changed() {
		t.Fatalf("second run: %+v", again.Changes)
	}
}

// A setup that has both hooks and the old matcher only gets the matcher; a hook somebody wrote by hand, with a
// matcher or a command of their own, is left as it is.
func TestNoPluginWidensOnlyTheHookAnOlderInitWrote(t *testing.T) {
	dir := gitProject(t)
	const stop = `"Stop": [{"hooks": [{"type": "command", "command": "daleq hook stop; exit $LASTEXITCODE", "timeout": 300}]}]`
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"hooks": {"PreToolUse": [{"matcher": "^(Bash|PowerShell)$", "hooks": [{"type": "command", "command": "daleq hook pretooluse; exit $LASTEXITCODE", "timeout": 10, "onFailure": "continue"}]}], `+stop+`}}`)
	res := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()})
	s := read(t, filepath.Join(dir, ".claude", "settings.json"))
	if actions(res)[".claude/settings.json"] != "updated" || !strings.Contains(s, strconv.Quote(HookMatcher)) ||
		strings.Count(s, StopHookCmd) != 1 || strings.Count(s, "daleq hook pretooluse") != 1 {
		t.Fatalf("%+v\n%s", res.Changes, s)
	}
	if again := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()}); again.Changed() {
		t.Fatalf("second run: %+v", again.Changes)
	}

	for _, own := range []string{
		`{"matcher": "Bash", "hooks": [{"type": "command", "command": "daleq hook pretooluse"}]}`,
		`{"matcher": "^(Bash|PowerShell)$", "hooks": [{"type": "command", "command": "DALEQ_HOOK=strict daleq hook pretooluse"}]}`,
	} {
		dir := gitProject(t)
		before := `{"hooks": {"PreToolUse": [` + own + `], ` + stop + `}}`
		writeFile(t, filepath.Join(dir, ".claude", "settings.json"), before)
		res := run(t, Options{Dir: dir, NoPlugin: true, UserDir: t.TempDir()})
		if actions(res)[".claude/settings.json"] != "skipped" || read(t, filepath.Join(dir, ".claude", "settings.json")) != before {
			t.Fatalf("a hand-written hook was changed: %+v", res.Changes)
		}
	}
}

// The plugin registers each hook once: one PreToolUse group whose matcher covers the shells and the file tools,
// with one command for both the waiting rules and the test guard, and one Stop hook without a matcher.
func TestThePluginRegistersEachHookOnce(t *testing.T) {
	var f struct {
		Hooks map[string][]struct {
			Matcher *string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join("..", "..", "hooks", "hooks.json"))), &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Hooks) != 2 {
		t.Fatalf("hooks.json has %d events, want PreToolUse and Stop", len(f.Hooks))
	}
	pre, stop := f.Hooks["PreToolUse"], f.Hooks["Stop"]
	if len(pre) != 1 || pre[0].Matcher == nil || *pre[0].Matcher != HookMatcher || len(pre[0].Hooks) != 1 || pre[0].Hooks[0].Command != HookCmd {
		t.Fatalf("PreToolUse: %+v", pre)
	}
	if len(stop) != 1 || stop[0].Matcher != nil || len(stop[0].Hooks) != 1 || stop[0].Hooks[0].Command != StopHookCmd {
		t.Fatalf("Stop: %+v", stop)
	}
}

func TestOutsideGitAndWithoutKnownCommands(t *testing.T) {
	dir := t.TempDir()
	res := run(t, Options{Dir: dir, UserDir: t.TempDir(), NoClaudeMD: true})
	if _, ok := actions(res)[".gitignore"]; ok {
		t.Fatal("no .gitignore outside git")
	}
	if _, ok := actions(res)["CLAUDE.md"]; ok {
		t.Fatal("--no-claude-md")
	}
	tasks, err := project.Tasks(dir)
	if err != nil || len(tasks) != 0 {
		t.Fatalf("a starter with no tasks still loads: %v %v", tasks, err)
	}
}

func TestDetectsPackageScriptsWithTheirPackageManager(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{"scripts": {"test": "vitest", "build": "vite build", "dev": "vite"}}`)
	writeFile(t, filepath.Join(dir, "pnpm-lock.yaml"), "")
	tasks, _ := detectTasks(dir)
	var got []string
	for _, tk := range tasks {
		got = append(got, tk.cmd)
	}
	if strings.Join(got, ",") != "pnpm run build,pnpm run test" {
		t.Fatalf("%v", got)
	}
}
