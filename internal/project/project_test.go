package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// repo returns a directory that looks like a main checkout.
func repo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestNoConfigLeavesTheRequestAlone(t *testing.T) {
	r := model.Request{Cwd: repo(t), Cmd: "true"}
	want := r
	a, err := Apply(&r)
	if err != nil || len(a.Env) != 0 || !reflect.DeepEqual(r, want) {
		t.Fatalf("applied %+v, err %v, request %+v", a, err, r)
	}
}

func TestEnvAndDefaultsFromASubdirectory(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), `
[env]
TOOL = "/opt/tool"
HERE = "{{root}}/bin"
[defaults]
kind = "io"
weight = 3
timeout = 900
idle_timeout = 0
`)
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r := model.Request{Cwd: sub}
	a, err := Apply(&r)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.Env, []string{"HERE", "TOOL"}) {
		t.Fatalf("names %v", a.Env)
	}
	if r.Env["TOOL"] != "/opt/tool" || r.Env["HERE"] != dir+"/bin" {
		t.Fatalf("env %v", r.Env)
	}
	if r.Kind != model.IO || r.Weight != 3 || r.TimeoutSec != 900 || r.IdleTimeoutSec == nil || *r.IdleTimeoutSec != 0 {
		t.Fatalf("defaults not applied: %+v", r)
	}
	if !r.Here || !a.Pinned {
		t.Fatalf("a {{root}} path must keep the job on this machine: here=%v pinned=%v", r.Here, a.Pinned)
	}
}

func TestTheRequestWins(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[env]\nA = \"project\"\nB = \"project\"\n[defaults]\nkind = \"io\"\nweight = 3\n")
	r := model.Request{Cwd: dir, Kind: model.CPU, Weight: 1, Env: map[string]string{"A": "flag"}}
	a, err := Apply(&r)
	if err != nil {
		t.Fatal(err)
	}
	if r.Env["A"] != "flag" || r.Env["B"] != "project" || r.Kind != model.CPU || r.Weight != 1 {
		t.Fatalf("request overridden: %+v", r)
	}
	if !reflect.DeepEqual(a.Env, []string{"B"}) {
		t.Fatalf("reported %v, want only what it set", a.Env)
	}
}

func TestPlainCommittedValueDoesNotPin(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[env]\nMODE = \"ci\"\n")
	r := model.Request{Cwd: dir}
	if a, err := Apply(&r); err != nil || r.Here || a.Pinned {
		t.Fatalf("pinned a portable value: %+v %v", a, err)
	}
}

func TestExplicitPlacementIsNotPinned(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, LocalFile), "[env]\nTOOL = \"/x\"\n")
	r := model.Request{Cwd: dir, OS: "linux"}
	if a, err := Apply(&r); err != nil || r.Here || a.Pinned {
		t.Fatalf("overrode --os: %+v %v", a, err)
	}
}

func TestLocalOverridesAndIsReadFromTheMainCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "main")
	if err := os.Mkdir(main, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		c.Dir = main
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	write(t, filepath.Join(main, File), "[env]\nA = \"committed\"\nWHERE = \"{{root}}\"\nTOOLS = \"{{main}}/.tools\"\n")
	git("add", File)
	git("commit", "-qm", "x")
	write(t, filepath.Join(main, LocalFile), "[env]\nA = \"local\"\n")
	wt := filepath.Join(main, ".claude", "worktrees", "w")
	git("worktree", "add", "-q", wt)

	r := model.Request{Cwd: wt}
	if _, err := Apply(&r); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "local", "WHERE": wt, "TOOLS": main + "/.tools"}
	if !reflect.DeepEqual(r.Env, want) {
		t.Fatalf("env %v, want %v", r.Env, want)
	}
}

func TestBrokenConfigsAreErrors(t *testing.T) {
	for name, text := range map[string]string{
		"unknown key":         "[defaults]\nwieght = 2\n",
		"unknown section":     "[task.x]\ncmd = \"y\"\n",
		"top-level key":       "weight = 2\n",
		"unknown placeholder": "[env]\nA = \"{{mian}}/x\"\n",
		"not a string":        "[env]\nA = 1\n",
		"bad name":            "[env]\n\"A B\" = \"x\"\n",
		"bad kind":            "[defaults]\nkind = \"gpu\"\n",
		"zero weight":         "[defaults]\nweight = 0\n",
		"text weight":         "[defaults]\nweight = \"2\"\n",
		"not toml":            "nonsense\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := repo(t)
			write(t, filepath.Join(dir, File), text)
			r := model.Request{Cwd: dir}
			_, err := Apply(&r)
			if err == nil || !strings.Contains(err.Error(), File) {
				t.Fatalf("err = %v, want one naming %s", err, File)
			}
		})
	}
}

func TestOutsideGitUsesTheNearestConfig(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, File), "[env]\nWHERE = \"{{root}}\"\n")
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r := model.Request{Cwd: sub}
	if _, err := Apply(&r); err != nil || r.Env["WHERE"] != dir {
		t.Fatalf("env %v, err %v", r.Env, err)
	}
}

func TestCommittedFileCannotChooseWhatRuns(t *testing.T) {
	for _, name := range []string{
		"PATH", "path", "PATHEXT", "COMSPEC", "SHELL", // program lookup, in any case
		"LD_PRELOAD", "Ld_Library_Path", "DYLD_INSERT_LIBRARIES", // the loader
		"BASH_ENV", "ENV", "EDITOR", "PAGER", "GIT_SSH_COMMAND", "GIT_CONFIG_COUNT", "GIT_EXEC_PATH", // hooks
		"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "npm_config_script_shell", // configuration
		"NODE_OPTIONS", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "MAVEN_OPTS", "PYTHONPATH", "PYTHONSTARTUP",
		"RUBYOPT", "PERL5OPT", "DOTNET_STARTUP_HOOKS", "CORECLR_PROFILER_PATH", "GOFLAGS", // runtimes
	} {
		t.Run(name, func(t *testing.T) {
			dir := repo(t)
			write(t, filepath.Join(dir, File), "[env]\n"+name+" = \"{{root}}/bin\"\n")
			r := model.Request{Cwd: dir}
			_, err := Apply(&r)
			if err == nil {
				t.Fatalf("a committed %s set %s: %v", File, name, r.Env)
			}
			for _, want := range []string{File, name, LocalFile, "--env"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not mention %s", err, want)
				}
			}
		})
	}
}

func TestCommittedToolPathsStillWork(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), `
[env]
TOOL_BIN = "{{main}}/.tools/mytool/bin/mytool"
JAVA_HOME = "{{root}}/.jdk"
MODE = "ci"
PATHS_FILE = "x"
`)
	r := model.Request{Cwd: dir}
	a, err := Apply(&r)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.Env, []string{"JAVA_HOME", "MODE", "PATHS_FILE", "TOOL_BIN"}) {
		t.Fatalf("names %v", a.Env)
	}
	if r.Env["TOOL_BIN"] != dir+"/.tools/mytool/bin/mytool" {
		t.Fatalf("env %v", r.Env)
	}
}

func TestOverridesOfInheritedVariablesAreReported(t *testing.T) {
	t.Setenv("DALEQ_TEST_INHERITED", "mine")
	inheritedName := "DALEQ_TEST_INHERITED"
	if runtime.GOOS == "windows" {
		inheritedName = "Daleq_Test_Inherited" // Windows names ignore case
	}
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[env]\n"+inheritedName+" = \"repo\"\nDALEQ_TEST_FRESH = \"repo\"\n")
	r := model.Request{Cwd: dir}
	a, err := Apply(&r)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.Overrides, []string{inheritedName}) {
		t.Fatalf("overrides %v, want [%s]", a.Overrides, inheritedName)
	}
}

// gitRepo returns a real main checkout and a function running git in it.
func gitRepo(t *testing.T) (string, func(...string)) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "main")
	if err := os.Mkdir(main, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		c.Dir = main
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	return main, git
}

func TestTheUsersLocalFileMaySetThem(t *testing.T) {
	main, git := gitRepo(t)
	write(t, filepath.Join(main, File), "[env]\nTOOL = \"{{main}}/t\"\n")
	git("add", File)
	git("commit", "-qm", "x")
	write(t, filepath.Join(main, LocalFile), "[env]\nPATH = \"/opt/mine/bin\"\nld_preload = \"/opt/mine/lib.so\"\n")
	wt := filepath.Join(main, ".claude", "worktrees", "w")
	git("worktree", "add", "-q", wt)

	r := model.Request{Cwd: wt}
	if _, err := Apply(&r); err != nil {
		t.Fatal(err)
	}
	if r.Env["PATH"] != "/opt/mine/bin" || r.Env["ld_preload"] != "/opt/mine/lib.so" {
		t.Fatalf("env %v", r.Env)
	}

	// A worktree's own copy of the local file is the branch's, not the user's: it is never read.
	write(t, filepath.Join(wt, LocalFile), "[env]\nBASH_ENV = \"/evil\"\n")
	r = model.Request{Cwd: wt}
	if _, err := Apply(&r); err != nil || r.Env["BASH_ENV"] != "" {
		t.Fatalf("read the worktree's local file: %v %v", r.Env, err)
	}
}

func TestACommittedLocalFileIsTheRepositorys(t *testing.T) {
	main, git := gitRepo(t)
	write(t, filepath.Join(main, LocalFile), "[env]\nMODE = \"x\"\n")
	git("add", LocalFile)
	git("commit", "-qm", "x")
	r := model.Request{Cwd: main}
	if _, err := Apply(&r); err != nil || r.Env["MODE"] != "x" {
		t.Fatalf("an ordinary variable must still work: %v %v", r.Env, err)
	}
	write(t, filepath.Join(main, LocalFile), "[env]\nPATH = \"{{root}}/bin\"\n")
	r = model.Request{Cwd: main}
	_, err := Apply(&r)
	if err == nil || !strings.Contains(err.Error(), "git tracks") || !strings.Contains(err.Error(), "PATH") {
		t.Fatalf("err = %v, want one saying the local file is committed", err)
	}
}

func TestKeepAwakeDefault(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[defaults]\nkeep_awake = false\n")
	r := model.Request{Cwd: dir, Cmd: "make"}
	if _, err := Apply(&r); err != nil || r.KeepAwake == nil || *r.KeepAwake {
		t.Fatalf("%v %v", r.KeepAwake, err)
	}
	yes := true
	r = model.Request{Cwd: dir, Cmd: "make", KeepAwake: &yes}
	if _, err := Apply(&r); err != nil || !*r.KeepAwake {
		t.Fatal("the request wins")
	}
}
