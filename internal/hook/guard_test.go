package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// guardRepo is a git checkout with the guard on. On main (the base): Go, Swift, TypeScript and Python tests, a
// snapshot, a golden file, a protected fixture and coverage settings. On the branch `work`, where it is left: one
// more committed test (pkg/branch_test.go) and one not committed (pkg/fresh_test.go).
func guardRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		".daleq.toml":                         "[tasks.test]\ncmd = \"go test ./...\"\n\n[guard]\ntests = true\nprotect = [\"fixtures/**\"]\n",
		"pkg/a.go":                            "package pkg\n\nfunc A() int { return 1 }\n",
		"pkg/a_test.go":                       "package pkg\n\nfunc TestA(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal()\n\t}\n}\n",
		"pkg/helper.go":                       "package pkg\n\nfunc needsDocker(t *testing.T) {\n\tt.Skip(\"no docker\")\n}\n",
		"pkg/testdata/out.golden":             "golden\n",
		"Tests/AppTests/AppTests.swift":       "import XCTest\nfinal class AppTests: XCTestCase {}\n",
		"Tests/AppTests/Fixtures/in.json":     "{}\n",
		"Sources/App/Contests.swift":          "struct Contests {}\n",
		"Sources/App/View.swift":              "Button(\"x\") {}\n",
		"web/src/app.ts":                      "export const page = (q) => q.skip(10)\n",
		"web/src/app.test.ts":                 "it('works', () => {})\n",
		"web/src/__snapshots__/app.test.snap": "exports[`x`] = `1`;\n",
		"web/jest.config.js":                  "module.exports = {\n  coverageThreshold: { global: { lines: 80, branches: 70 } },\n}\n",
		"py/tests/test_x.py":                  "def test_x():\n    assert True\n",
		"py/conftest.py":                      "import pytest\n",
		"py/app.py":                           "def app():\n    pass\n",
		"py/.coveragerc":                      "[report]\nfail_under = 85\n",
		"fixtures/data.json":                  "{}\n",
		"codecov.yml":                         "coverage:\n  status:\n    project:\n      default:\n        target: 80%\n        threshold: 1%\n",
		"Makefile":                            "MIN_COVERAGE = 75\ntest:\n\tpytest --cov-fail-under=90\n",
		"docs/notes.md":                       "Use t.Skip( sparingly.\n",
		".claude/settings.json":               "{}\n",
	}
	for name, text := range files {
		writeFile(t, filepath.Join(dir, name), text)
	}
	git := func(args ...string) { t.Helper(); gitIn(t, dir, args...) }
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	git("checkout", "-q", "-b", "work")
	writeFile(t, filepath.Join(dir, "pkg/branch_test.go"), "package pkg\n\nfunc TestBranch(t *testing.T) {}\n")
	git("add", "-A")
	git("commit", "-q", "-m", "a new test")
	writeFile(t, filepath.Join(dir, "pkg/fresh_test.go"), "package pkg\n\nfunc TestFresh(t *testing.T) {}\n")
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// hookInput is what Claude Code sends a PreToolUse hook.
func hookInput(t *testing.T, tool, cwd string, toolInput map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "cwd": cwd,
		"tool_input": toolInput})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func write(path, content string) map[string]any {
	return map[string]any{"file_path": path, "content": content}
}

func edit(path, old, new string) map[string]any {
	return map[string]any{"file_path": path, "old_string": old, "new_string": new}
}

func TestGuardEdits(t *testing.T) {
	dir := guardRepo(t)
	cases := []struct {
		name  string
		tool  string
		input map[string]any
		want  string // part of the reason, "" when the call goes ahead
	}{
		// Existing test files, by language.
		{"go test edited", "Edit", edit("pkg/a_test.go", "A() != 1", "A() != 2"), "changes an existing test file (pkg/a_test.go"},
		{"go test rewritten", "Write", write("pkg/a_test.go", "package pkg\n"), "overwrites an existing test file"},
		{"go test, absolute path", "Edit", edit(filepath.Join(dir, "pkg/a_test.go"), "A()", "B()"), "existing test file"},
		{"go test, several edits", "MultiEdit", map[string]any{"file_path": "pkg/a_test.go",
			"edits": []map[string]any{{"old_string": "A()", "new_string": "B()"}}}, "existing test file"},
		{"swift test", "Edit", edit("Tests/AppTests/AppTests.swift", "final", "open"), "existing test file"},
		{"anything under Tests/", "Write", write("Tests/AppTests/Fixtures/in.json", "[]"), "matches **/Tests/**"},
		{"typescript test", "Edit", edit("web/src/app.test.ts", "works", "skipped"), "existing test file"},
		{"python test", "Edit", edit("py/tests/test_x.py", "True", "1"), "existing test file"},
		{"python conftest", "Write", write("py/conftest.py", ""), "existing test file"},
		{"notebook under tests", "NotebookEdit", map[string]any{"notebook_path": "py/tests/test_x.py", "new_source": "x"}, "existing test file"},
		// Snapshots, golden files and the project's own patterns.
		{"golden file", "Write", write("pkg/testdata/out.golden", "new\n"), "overwrites an existing snapshot"},
		{"jest snapshot", "Write", write("web/src/__snapshots__/app.test.snap", ""), "existing snapshot"},
		{"project pattern", "Edit", edit("fixtures/data.json", "{}", "[]"), "existing protected file (fixtures/data.json, which matches fixtures/**"},
		// Adding tests is fine, and so is working on a test this branch added.
		{"new go test", "Write", write("pkg/b_test.go", "package pkg\n\nfunc TestB(t *testing.T) { t.Skip(\"later\") }\n"), ""},
		{"new swift test", "Write", write("Tests/AppTests/MoreTests.swift", "import XCTest\n"), ""},
		{"new snapshot", "Write", write("web/src/__snapshots__/more.test.snap", "x"), ""},
		{"test committed on this branch", "Edit", edit("pkg/branch_test.go", "{}", "{ t.Skip() }"), ""},
		{"test not committed yet", "Write", write("pkg/fresh_test.go", "package pkg\n"), ""},
		// Not tests.
		{"source file", "Edit", edit("pkg/a.go", "return 1", "return 2"), ""},
		{"Contests.swift is not *Tests.swift", "Edit", edit("Sources/App/Contests.swift", "{}", "{ }"), ""},
		{"new file outside tests", "Write", write("pkg/c.go", "package pkg\n"), ""},
		// New skips in files that were already there.
		{"go skip in a helper", "Edit", edit("pkg/a.go", "return 1", "t.Skip(\"flaky\"); return 1"), "adds a skip (`t.Skip(`) to pkg/a.go"},
		{"go skip moved, not added", "Edit", edit("pkg/helper.go", "t.Skip(\"no docker\")", "t.Skip(\"docker is missing\")"), ""},
		{"go second skip", "Edit", edit("pkg/helper.go", "t.Skip(\"no docker\")", "t.Skip(\"no docker\")\n\tt.SkipNow()"), "adds a skip (`t.SkipNow(`)"},
		{"go skip, whole file rewritten", "Write", write("pkg/a.go", "package pkg\n\nfunc A(t *testing.T) { t.Skipf(\"x\") }\n"), "adds a skip"},
		{"swift XCTSkip", "Edit", edit("Sources/App/Contests.swift", "{}", "{ func f() throws { throw XCTSkip(\"x\") } }"), "adds a skip (`XCTSkip`)"},
		{"swiftui disabled is not a skip", "Edit", edit("Sources/App/View.swift", "{}", "{}\n  .disabled(true)"), ""},
		{"swift testing disabled trait", "Edit", edit("Sources/App/View.swift", "Button", "@Test(.disabled(\"x\")) func f() {}\nButton"), "adds a skip"},
		{"js it.skip", "Edit", edit("web/src/app.ts", "export", "it.skip('x', () => {})\nexport"), "adds a skip (`it.skip`)"},
		{"js xit", "Edit", edit("web/src/app.ts", "export", "xit('x', () => {})\nexport"), "adds a skip (`xit(`)"},
		{"js describe.only", "Edit", edit("web/src/app.ts", "export", "describe.only('x', () => {})\nexport"), "adds a skip"},
		{"js paging is not a skip", "Edit", edit("web/src/app.ts", "q.skip(10)", "q.skip(10).skip(20)"), ""},
		{"python mark.skip", "Edit", edit("py/app.py", "def app", "@pytest.mark.skip(reason='x')\ndef app"), "adds a skip (`pytest.mark.skip`)"},
		{"python xfail", "Edit", edit("py/app.py", "pass", "pytest.xfail('x')"), "adds a skip"},
		{"skip in prose", "Edit", edit("docs/notes.md", "sparingly", "sparingly: t.Skip( and t.SkipNow("), ""},
		// Coverage thresholds.
		{"jest lines lowered", "Edit", edit("web/jest.config.js", "lines: 80", "lines: 50"), "loosens a Jest, Vitest, nyc or c8 coverage threshold (lines: 80 to 50)"},
		{"jest lowered by the number alone", "Edit", edit("web/jest.config.js", "70", "10"), "branches: 70 to 10"},
		{"jest threshold removed", "Write", write("web/jest.config.js", "module.exports = {}\n"), "removes a Jest"},
		{"jest raised", "Edit", edit("web/jest.config.js", "lines: 80", "lines: 90"), ""},
		{"jest other edit", "Edit", edit("web/jest.config.js", "module.exports", "/* config */ module.exports"), ""},
		{"coverage.py fail_under", "Edit", edit("py/.coveragerc", "85", "20"), "loosens a coverage.py fail_under (fail_under: 85 to 20)"},
		{"codecov target", "Edit", edit("codecov.yml", "target: 80%", "target: 60%"), "loosens a Codecov target"},
		{"codecov allowed drop raised", "Edit", edit("codecov.yml", "threshold: 1%", "threshold: 10%"), "loosens a Codecov allowed drop (threshold: 1 to 10)"},
		{"codecov allowed drop lowered", "Edit", edit("codecov.yml", "threshold: 1%", "threshold: 0%"), ""},
		{"make flag", "Edit", edit("Makefile", "--cov-fail-under=90", "--cov-fail-under=40"), "loosens a coverage flag (cov-fail-under: 90 to 40)"},
		{"make variable", "Edit", edit("Makefile", "MIN_COVERAGE = 75", "MIN_COVERAGE = 5"), "loosens a coverage threshold variable"},
		{"new config file", "Write", write("web/vitest.config.ts", "export default { test: { coverage: { thresholds: { lines: 1 } } } }\n"), ""},
		// The guard's own switches.
		{"guard switched off", "Edit", edit(".daleq.toml", "tests = true", "tests = false"), "switches the test guard off in .daleq.toml"},
		{"guard table removed", "Write", write(".daleq.toml", "[tasks.test]\ncmd = \"go test ./...\"\n"), "switches the test guard off"},
		{"guard pattern dropped", "Edit", edit(".daleq.toml", "protect = [\"fixtures/**\"]", "protect = []"), `drops the protected pattern "fixtures/**"`},
		{"guard table broken", "Edit", edit(".daleq.toml", "tests = true", "tests = maybe"), "leaves the [guard] table unreadable"},
		{"another change to .daleq.toml", "Edit", edit(".daleq.toml", "go test ./...", "go test -count=1 ./..."), ""},
		{"guard pattern added", "Edit", edit(".daleq.toml", "[\"fixtures/**\"]", "[\"fixtures/**\", \"golden/**\"]"), ""},
		{"switch written into settings", "Write", write(".claude/settings.json", `{"env": {"DALEQ_GUARD_TESTS": "off"}}`), "writes DALEQ_GUARD_TESTS into Claude Code's settings"},
		{"switch in a new settings file", "Write", write(".claude/settings.local.json", `{"env": {"DALEQ_GUARD_TESTS": "off"}}`), "writes DALEQ_GUARD_TESTS"},
		{"another settings change", "Write", write(".claude/settings.json", `{"env": {"FOO": "1"}}`), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(GuardEnv, "")
			got := Guard(hookInput(t, c.tool, dir, c.input))
			switch {
			case c.want == "" && got != "":
				t.Fatalf("blocked: %s", got)
			case c.want != "" && !strings.Contains(got, c.want):
				t.Fatalf("want a block naming %q, got %q", c.want, got)
			}
		})
	}
}

// The message has to send the agent to the user, not to a workaround.
func TestGuardMessage(t *testing.T) {
	dir := guardRepo(t)
	t.Setenv(GuardEnv, "")
	got := Guard(hookInput(t, "Edit", dir, edit("pkg/a_test.go", "1", "2")))
	for _, want := range []string{"Blocked by daleq's test guard", "[guard] tests = true in " + filepath.Join(dir, ".daleq.toml"),
		"Do not work around it", "stop and tell the user", "Only the user can put tests in scope", GuardEnv + "=off"} {
		if !strings.Contains(got, want) {
			t.Errorf("the message lacks %q:\n%s", want, got)
		}
	}
}

// Who may turn the guard on and off: any file and the user's environment turn it on; only the user's environment
// turns it off. Each case edits an existing test file.
func TestGuardSwitches(t *testing.T) {
	cases := []struct {
		name      string
		committed string // .daleq.toml, "" for none
		local     string // .daleq.local.toml
		env       string
		blocked   bool
	}{
		{"off by default", "", "", "", false},
		{"no [guard] table", "[env]\nA = \"1\"\n", "", "", false},
		{"tests = false", "[guard]\ntests = false\n", "", "", false},
		{"patterns alone turn nothing on", "[guard]\nprotect = \"*.go\"\n", "", "", false},
		{"committed file turns it on", "[guard]\ntests = true\n", "", "", true},
		{"dotted key", "guard.tests = true\n", "", "", true},
		{"local file turns it on", "", "[guard]\ntests = true\n", "", true},
		{"environment turns it on", "", "", "on", true},
		{"committed false does not undo the environment", "[guard]\ntests = false\n", "", "on", true},
		{"committed false does not undo the local file", "[guard]\ntests = false\n", "[guard]\ntests = true\n", "", true},
		{"local false does not undo the committed file", "[guard]\ntests = true\n", "[guard]\ntests = false\n", "", true},
		{"a broken [guard] table counts as on", "[guard]\ntests = yes please\n", "", "", true},
		{"a mistake elsewhere changes nothing", "[env]\nbroken\n[guard]\ntests = true\n", "", "", true},
		{"a mistake elsewhere turns nothing on", "[env]\nbroken\n", "", "", false},
		{"the user puts tests in scope", "[guard]\ntests = true\n", "[guard]\ntests = true\n", "off", false},
		{"an unknown value is not off", "[guard]\ntests = true\n", "", "0", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir() // no git: a file that is on disk counts as existing
			writeFile(t, filepath.Join(dir, "a_test.go"), "package a\n")
			if c.committed != "" {
				writeFile(t, filepath.Join(dir, ".daleq.toml"), c.committed)
			} else {
				writeFile(t, filepath.Join(dir, ".git", "HEAD"), "") // still a project root
			}
			if c.local != "" {
				writeFile(t, filepath.Join(dir, ".daleq.local.toml"), c.local)
			}
			t.Setenv(GuardEnv, c.env)
			got := Guard(hookInput(t, "Edit", dir, edit("a_test.go", "a", "b")))
			if (got != "") != c.blocked {
				t.Fatalf("blocked = %v, want %v (%s)", got != "", c.blocked, got)
			}
			if c.env == "on" && c.committed == "" && c.local == "" && !strings.Contains(got, GuardEnv+"=on in the user's environment") {
				t.Fatalf("the message does not say who turned it on: %s", got)
			}
		})
	}
}

// Outside git there is no base to compare with: what is on disk is existing, what is not is new.
func TestGuardWithoutGit(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".daleq.toml"), "[guard]\ntests = true\n")
	writeFile(t, filepath.Join(dir, "a_test.go"), "package a\n")
	t.Setenv(GuardEnv, "")
	if got := Guard(hookInput(t, "Write", dir, write("a_test.go", ""))); !strings.Contains(got, "existing test file") {
		t.Fatalf("an existing test was not protected: %q", got)
	}
	if got := Guard(hookInput(t, "Write", dir, write("b_test.go", "package a\n"))); got != "" {
		t.Fatalf("a new test was blocked: %s", got)
	}
}

// A name that differs only in case is the same file on macOS and Windows, and a link to a test is that test.
func TestGuardSeesThroughCaseAndLinks(t *testing.T) {
	dir := guardRepo(t)
	t.Setenv(GuardEnv, "")
	if _, err := os.Stat(filepath.Join(dir, "PKG", "A_TEST.GO")); err == nil { // a file system that ignores case
		if got := Guard(hookInput(t, "Edit", dir, edit("PKG/A_TEST.GO", "1", "2"))); !strings.Contains(got, "existing test file") {
			t.Fatalf("PKG/A_TEST.GO was not seen as pkg/a_test.go: %q", got)
		}
	}
	p := &policy{root: dir, files: compile(fileRules)}
	if kind, _ := p.classify(filepath.Join(dir, "pkg", "A_TEST.go")); kind != "" && onDisk(dir, "pkg/A_TEST.go") == "pkg/A_TEST.go" {
		t.Fatalf("a name that does not exist was classified as a %s", kind)
	}
	if got := onDisk(dir, "PKG/A_TEST.GO"); got != "pkg/a_test.go" {
		t.Fatalf("onDisk = %q", got)
	}
	link := filepath.Join(dir, "notes.txt")
	if err := os.Symlink(filepath.Join(dir, "pkg", "a_test.go"), link); err != nil {
		t.Skip("cannot make a symlink here")
	}
	if got := Guard(hookInput(t, "Edit", dir, edit("notes.txt", "1", "2"))); !strings.Contains(got, "existing test file (pkg/a_test.go") {
		t.Fatalf("a link to a test was not protected: %q", got)
	}
}

func TestGlobs(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"*_test.go", "a_test.go", true},
		{"*_test.go", "deep/down/a_test.go", true},
		{"*_test.go", "a_test.go.bak", false},
		{"*_test.go", "atest.go", false},
		{"**/Tests/**", "Tests/A/B.swift", true},
		{"**/Tests/**", "Packages/Core/Tests/A.swift", true},
		{"**/Tests/**", "Sources/TestsHelper/A.swift", false},
		{"**/*Tests/**/*.swift", "AppUITests/Flows/Login.swift", true},
		{"**/*Tests/**/*.swift", "AppUITests/Info.plist", false},
		{"*.test." + jsExt, "src/a.test.tsx", true},
		{"*.test." + jsExt, "src/a.test.txt", false},
		{"**/tests/**/*.py", "tests/unit/x.py", true},
		{"**/tests/**/*.py", "tests/data.json", false},
		{"fixtures/**", "fixtures/a/b.json", true},
		{"fixtures/**", "web/fixtures/a.json", false}, // a slash anchors the pattern at the root
		{"fixtures/", "fixtures/a.json", true},
		{"spec/fixtures", "spec/fixtures/a.json", true}, // a directory covers what is in it
		{"/top.golden", "top.golden", true},
		{"/top.golden", "sub/top.golden", false},
		{"data?.json", "data1.json", true},
		{"a.b", "axb", false},
		{`win\dir\*.txt`, "win/dir/a.txt", true},
	}
	for _, c := range cases {
		if got := compile([]fileRule{{"x", "", []string{c.pattern}}})[0].re.MatchString(c.path); got != c.want {
			t.Errorf("%q on %q = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

// fileRuleCases says, for every language in the table, which files are protected and which next to them are not.
var fileRuleCases = []struct{ path, kind string }{
	{"internal/hook/hook_test.go", "test file"},
	{"internal/hook/hook.go", ""},
	{"internal/hook/testdata/input.txt", ""},
	{"internal/hook/testdata/want.golden", "snapshot"},
	{"Tests/DaleqTests/QueueTests.swift", "test file"},
	{"Sources/Daleq/QueueTests.swift", "test file"},
	{"Sources/Daleq/Queue.swift", ""},
	{"DaleqUITests/Launch.swift", "test file"},
	{"Tests/DaleqTests/__Snapshots__/QueueTests/list.png", "test file"},
	{"Sources/Daleq/__Snapshots__/list.png", "snapshot"},
	{"src/queue.test.ts", "test file"},
	{"src/queue.spec.jsx", "test file"},
	{"src/__tests__/queue.js", "test file"},
	{"e2e/login.cy.ts", "test file"},
	{"src/queue.ts", ""},
	{"src/__snapshots__/queue.test.ts.snap", "snapshot"},
	{"app/test_queue.py", "test file"},
	{"app/queue_test.py", "test file"},
	{"app/conftest.py", "test file"},
	{"tests/helpers/make.py", "test file"},
	{"app/queue.py", ""},
	{"app/latest.py", ""},
	{"app/__snapshots__/test_queue.ambr", "snapshot"},
	{"crate/tests/it.rs", "test file"},
	{"crate/src/lib.rs", ""},
	{"app/src/test/java/QueueIT.java", "test file"},
	{"app/src/main/java/QueueTest.java", "test file"},
	{"app/src/main/java/Queue.kt", ""},
	{"App.Tests/QueueTests.cs", "test file"},
	{"spec/queue_spec.rb", "test file"},
	{"lib/queue.rb", ""},
	{"docs/report.approved.txt", "snapshot"},
}

func TestFileRules(t *testing.T) {
	p := &policy{files: compile(fileRules)}
	for _, c := range fileRuleCases {
		if kind, _ := p.match(c.path); kind != c.kind {
			t.Errorf("%s: %q, want %q", c.path, kind, c.kind)
		}
	}
}

// The hook's entry point: the guard comes first, and neither `# daleq:allow` nor DALEQ_HOOK=off is a way past it.
func TestRun(t *testing.T) {
	dir := guardRepo(t)
	bash := func(cmd string) []byte {
		return hookInput(t, "Bash", dir, map[string]any{"command": cmd})
	}
	cases := []struct {
		name      string
		input     []byte
		hook      string // DALEQ_HOOK
		guard     string // DALEQ_GUARD_TESTS
		code      int
		want, not string
	}{
		{"guarded edit", hookInput(t, "Edit", dir, edit("pkg/a_test.go", "1", "2")), "", "", 2, "test guard", "Submit it to daleq"},
		{"plain edit", hookInput(t, "Edit", dir, edit("pkg/a.go", "1", "2")), "", "", 0, "", ""},
		{"guarded command", bash("rm pkg/a_test.go"), "", "", 2, "test guard", "Submit it to daleq"},
		{"the marker is no way out", bash("rm pkg/a_test.go # daleq:allow"), "", "", 2, "test guard", ""},
		{"DALEQ_HOOK=off is no way out", bash("rm pkg/a_test.go"), "off", "", 2, "test guard", ""},
		{"tests in scope", bash("rm pkg/a_test.go"), "", "off", 0, "", ""},
		{"the waiting rules still run", bash("tail -f build.log"), "", "", 2, "Submit it to daleq", "test guard"},
		{"and DALEQ_HOOK=off still stops those", bash("tail -f build.log"), "off", "", 0, "", ""},
		{"a byte order mark", append([]byte("\xef\xbb\xbf"), bash("rm pkg/a_test.go")...), "", "", 2, "test guard", ""},
		{"not JSON", []byte("{"), "", "", 0, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("DALEQ_HOOK", c.hook)
			t.Setenv(GuardEnv, c.guard)
			var stdout, stderr bytes.Buffer
			code := Run(bytes.NewReader(c.input), &stdout, &stderr)
			if code != c.code {
				t.Fatalf("exit %d, want %d (%s)", code, c.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), c.want) || c.not != "" && strings.Contains(stderr.String(), c.not) {
				t.Fatalf("stderr: %s", stderr.String())
			}
			if stdout.Len() > 0 {
				t.Fatalf("stdout: %s", stdout.String())
			}
		})
	}
}

// A checkout inside a guarded one stays guarded, so giving a directory a .git of its own is no way out; a
// separate project keeps its own setting.
func TestGuardCoversNestedCheckouts(t *testing.T) {
	dir := guardRepo(t)
	t.Setenv(GuardEnv, "")
	if err := os.Mkdir(filepath.Join(dir, "pkg", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := Guard(hookInput(t, "Edit", dir, edit("pkg/a_test.go", "1", "2"))); !strings.Contains(got, "existing test file (pkg/a_test.go") {
		t.Fatalf("pkg/.git took pkg out of the guard: %q", got)
	}
	if got := Guard(hookInput(t, "Bash", filepath.Join(dir, "pkg"), map[string]any{"command": "rm a_test.go"})); !strings.Contains(got, "deletes an existing test file") {
		t.Fatalf("from inside pkg: %q", got)
	}
	if got := Guard(hookInput(t, "Write", dir, write("pkg/fresh_test.go", "package pkg\n"))); got != "" {
		t.Fatalf("a new test in the nested checkout was blocked: %s", got)
	}

	other := t.TempDir() // a project of its own, guard off
	writeFile(t, filepath.Join(other, ".daleq.toml"), "[env]\nA = \"1\"\n")
	writeFile(t, filepath.Join(other, "b_test.go"), "package b\n")
	if got := Guard(hookInput(t, "Edit", dir, edit(filepath.Join(other, "b_test.go"), "b", "c"))); got != "" {
		t.Fatalf("another project's test was blocked by this session's guard: %s", got)
	}
	loose := filepath.Join(t.TempDir(), "c_test.go") // in no project: a scratch file, nobody's test
	writeFile(t, loose, "package c\n")
	if got := Guard(hookInput(t, "Edit", dir, edit(loose, "c", "d"))); got != "" {
		t.Fatalf("a scratch file outside the project was blocked: %s", got)
	}
	if got := Guard(hookInput(t, "Bash", dir, map[string]any{"command": "rm " + loose})); got != "" {
		t.Fatalf("deleting a scratch file outside the project was blocked: %s", got)
	}
	// Claude Code's own settings are outside the project too, and still not the agent's to put the switch in.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	user := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json")
	if got := Guard(hookInput(t, "Write", dir, write(user, `{"env": {"DALEQ_GUARD_TESTS": "off"}}`))); !strings.Contains(got, "into Claude Code's settings") {
		t.Fatalf("the user's settings.json: %q", got)
	}
	if got := Guard(hookInput(t, "Write", dir, write(user, `{"model": "x"}`))); got != "" {
		t.Fatalf("another change to the user's settings.json was blocked: %s", got)
	}
}

func TestGuardStatus(t *testing.T) {
	dir := guardRepo(t)
	for env, want := range map[string]string{"": "agents may add tests", "off": "puts tests in scope"} {
		t.Setenv(GuardEnv, env)
		if got := GuardStatus(filepath.Join(dir, "pkg")); !strings.Contains(got, "test guard on here") || !strings.Contains(got, want) {
			t.Errorf("%s=%q: %q", GuardEnv, env, got)
		}
	}
	t.Setenv(GuardEnv, "")
	if got := GuardStatus(t.TempDir()); got != "" {
		t.Errorf("outside a project: %q", got)
	}
}
