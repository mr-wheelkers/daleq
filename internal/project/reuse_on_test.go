package project

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestTaskReuseOn(t *testing.T) {
	dir := repo(t)
	globs := []string{"**/*.go", "go.mod", "go.sum"}
	write(t, filepath.Join(dir, File), "[tasks.test]\ncmd = \"go test ./...\"\nreuse_on = [\"**/*.go\", \"go.mod\", \"go.sum\"]\n"+
		"[tasks.lint]\ncmd = \"golangci-lint run\"\n")
	r := model.Request{Cwd: dir, Task: "test"}
	a, err := Apply(&r)
	if err != nil || !reflect.DeepEqual(r.ReuseOn, globs) || !reflect.DeepEqual(a.ReuseOn, globs) {
		t.Fatalf("the task's reuse_on narrows the request and is reported: %v, request %v, applied %v", err, r.ReuseOn, a.ReuseOn)
	}
	// What the request says wins, and then the project narrowed nothing.
	r = model.Request{Cwd: dir, Task: "test", ReuseOn: []string{"**"}}
	if a, err = Apply(&r); err != nil || !reflect.DeepEqual(r.ReuseOn, []string{"**"}) || a.ReuseOn != nil {
		t.Fatalf("the request's own reuse_on: %v, request %v, applied %v", err, r.ReuseOn, a.ReuseOn)
	}
	// Only the task that names globs gets them: never another task, never a plain command.
	for _, r := range []model.Request{{Cwd: dir, Task: "lint"}, {Cwd: dir, Cmd: "go test ./..."}} {
		if a, err := Apply(&r); err != nil || r.ReuseOn != nil || a.ReuseOn != nil {
			t.Fatalf("task %q cmd %q: %v, request %v, applied %v", r.Task, r.Cmd, err, r.ReuseOn, a.ReuseOn)
		}
	}
	// The machine's own file can take a task's globs away again.
	write(t, filepath.Join(dir, LocalFile), "[tasks.test]\nreuse_on = []\n")
	r = model.Request{Cwd: dir, Task: "test"}
	if a, err = Apply(&r); err != nil || len(r.ReuseOn) != 0 || len(a.ReuseOn) != 0 {
		t.Fatalf("reuse_on = [] in the local file: %v, request %v, applied %v", err, r.ReuseOn, a.ReuseOn)
	}

	for toml, want := range map[string]string{
		"[tasks.t]\ncmd = \"x\"\nreuse_on = [\"/etc/*\"]\n": "relative to the job's directory",
		"[tasks.t]\ncmd = \"x\"\nreuse_on = [\"[a-\"]\n":    "syntax error",
		"[tasks.t]\ncmd = \"x\"\nreuse_on = 3\n":            "array of strings",
	} {
		bad := repo(t)
		write(t, filepath.Join(bad, File), toml)
		r := model.Request{Cwd: bad, Task: "t"}
		if _, err := Apply(&r); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "tasks.t.reuse_on") {
			t.Errorf("%q: err = %v, want %q", toml, err, want)
		}
	}
}
