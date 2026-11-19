package project

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

const twoTasks = "\n[tasks.test]\ncmd = \"go test ./...\"\n\n[tasks.lint]\ncmd = \"go vet ./...\"\n"

func TestVerifyNamesTheProjectsTasks(t *testing.T) {
	dir := repo(t)
	if root, tasks, err := Verify(dir); root != dir || tasks != nil || err != nil {
		t.Fatalf("no config: %q %v %v", root, tasks, err)
	}
	write(t, filepath.Join(dir, File), twoTasks)
	if _, tasks, err := Verify(dir); tasks != nil || err != nil {
		t.Fatalf("no [verify]: %v %v", tasks, err)
	}
	write(t, filepath.Join(dir, File), "[verify]\ntasks = [\"test\", \"lint\", \"test\"]\n"+twoTasks)
	root, tasks, err := Verify(dir)
	if err != nil || root != dir || !reflect.DeepEqual(tasks, []string{"test", "lint"}) {
		t.Fatalf("%q %v %v", root, tasks, err)
	}
	// The key changes nothing for a submit.
	r := model.Request{Cwd: dir, Task: "test"}
	if a, err := Apply(&r); err != nil || len(a.Ignored) != 0 || r.Cmd != "go test ./..." {
		t.Fatalf("%+v %v %q", a, err, r.Cmd)
	}
	// This machine's own file replaces the list: an empty one turns the check off here.
	write(t, filepath.Join(dir, LocalFile), "[verify]\ntasks = []\n")
	if _, tasks, err := Verify(dir); len(tasks) != 0 || err != nil {
		t.Fatalf("local override: %v %v", tasks, err)
	}
}

func TestVerifyRefusesWhatItCannotCheck(t *testing.T) {
	for toml, want := range map[string]string{
		"[verify]\ntasks = [\"build\"]\n" + twoTasks:                                       `"build", which is not defined (tasks: lint, test)`,
		"[verify]\ntasks = [\"serve\"]\n\n[tasks.serve]\ncmd = \"x\"\nready_on = \"up\"\n": "never finishes",
		"[verify]\ntasks = 3\n" + twoTasks:                                                 "must be an array of task names",
		"[verify]\ntasks = [\"a b\"]\n" + twoTasks:                                         "is not a task name",
	} {
		dir := repo(t)
		write(t, filepath.Join(dir, File), toml)
		if _, tasks, err := Verify(dir); err == nil || tasks != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: tasks %v, err %v, want %q", toml, tasks, err, want)
		}
	}
	// A key of [verify] this daleq does not know is skipped like any other, not an error.
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[verify]\ntasks = [\"test\"]\nfuture = 1\n"+twoTasks)
	if _, tasks, err := Verify(dir); err != nil || len(tasks) != 1 {
		t.Fatalf("%v %v", tasks, err)
	}
}
