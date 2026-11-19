package hook

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const ciScript = "../../scripts/check-test-integrity.sh"

// The CI script carries its own copy of the file table, so that it runs without daleq. They must agree.
func TestCIScriptProtectsTheSameFiles(t *testing.T) {
	data, err := os.ReadFile(ciScript)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)\npatterns='(.*?)'\n`).FindSubmatch(data)
	if m == nil {
		t.Fatal("no patterns='…' block in the script")
	}
	var res []*regexp.Regexp
	for _, line := range strings.Split(string(m[1]), "\n") {
		res = append(res, regexp.MustCompile(line))
	}
	for _, c := range fileRuleCases {
		got := false
		for _, re := range res {
			got = got || re.MatchString(c.path)
		}
		if got != (c.kind != "") {
			t.Errorf("%s: the script protects it = %v, the hook says %q", c.path, got, c.kind)
		}
	}
}

func TestCIScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	script, err := filepath.Abs(ciScript)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		change func(t *testing.T, dir string) // on top of a branch that only adds a test
		base   string
		env    []string
		code   int
		want   []string
	}{
		{"a branch that only adds tests", nil, "main", nil, 0, nil},
		{"a modified test", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a_test.go"), "package pkg\n")
		}, "main", nil, 1, []string{"M pkg/a_test.go", `add the label "tests-in-scope"`}},
		{"a deleted snapshot and a renamed test", func(t *testing.T, dir string) {
			gitIn(t, dir, "rm", "-q", "pkg/testdata/out.golden")
			gitIn(t, dir, "mv", "web/src/app.test.ts", "web/src/app.disabled.ts")
		}, "main", nil, 1, []string{"D pkg/testdata/out.golden", "D web/src/app.test.ts"}},
		{"a new skip in a file that was there", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a.go"), "package pkg\n\nfunc A(t *testing.T) int {\n\tt.Skip(\"flaky\")\n\treturn 1\n}\n")
			writeFile(t, filepath.Join(dir, "py/app.py"), "@pytest.mark.skip\ndef app():\n    pass\n")
		}, "main", nil, 1, []string{"gained a skip", `pkg/a.go: 	t.Skip("flaky")`, "py/app.py: @pytest.mark.skip"}},
		{"a skip that only moved", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/helper.go"), "package pkg\n\nfunc needsDocker(t *testing.T) {\n\tt.Skip(\"docker is missing\")\n}\n")
		}, "main", nil, 0, nil},
		{"other changes", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a.go"), "package pkg\n\nfunc A() int { return 2 }\n")
			writeFile(t, filepath.Join(dir, "web/src/app.ts"), "export const page = (q) => q.skip(10).skip(20)\n")
		}, "main", nil, 0, nil},
		{"in scope by environment", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a_test.go"), "package pkg\n")
		}, "main", []string{"TESTS_IN_SCOPE=1"}, 0, []string{"M pkg/a_test.go", "allowed: TESTS_IN_SCOPE is set"}},
		{"in scope by label", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a_test.go"), "package pkg\n")
		}, "main", []string{"PR_LABELS=bug, tests-in-scope"}, 0, []string{`allowed: the pull request has the label "tests-in-scope"`}},
		{"another label", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a_test.go"), "package pkg\n")
		}, "main", []string{"PR_LABELS=bug,not-tests-in-scope"}, 1, []string{"M pkg/a_test.go"}},
		{"the base from the environment", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "pkg/a_test.go"), "package pkg\n")
		}, "", []string{"BASE_REF=main"}, 1, []string{"already on main"}},
		{"the project's own patterns", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "fixtures/data.json"), "[]\n")
		}, "main", []string{"TEST_PATTERNS=^fixtures/\n"}, 1, []string{"M fixtures/data.json"}},
		{"without them", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "fixtures/data.json"), "[]\n")
		}, "main", nil, 0, nil},
		{"no such base", nil, "origin/nowhere", nil, 2, []string{"cannot compare HEAD with origin/nowhere"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := guardRepo(t)
			if c.change != nil {
				c.change(t, dir)
				gitIn(t, dir, "add", "-A")
				gitIn(t, dir, "commit", "-q", "-m", "change")
			}
			cmd := exec.Command(sh, script)
			if c.base != "" {
				cmd.Args = append(cmd.Args, c.base)
			}
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "TESTS_IN_SCOPE=", "PR_LABELS=", "BASE_REF=", "GITHUB_BASE_REF=", "TEST_PATTERNS=", "TESTS_LABEL=")
			cmd.Env = append(cmd.Env, c.env...)
			out, err := cmd.CombinedOutput()
			code := 0
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != c.code {
				t.Fatalf("exit %d, want %d\n%s", code, c.code, out)
			}
			for _, want := range c.want {
				if !strings.Contains(string(out), want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if c.code == 0 && len(c.want) == 0 && len(out) > 0 {
				t.Errorf("unexpected output:\n%s", out)
			}
		})
	}
}
