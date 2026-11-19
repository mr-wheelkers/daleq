package project

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// A task made a server by a ready probe (#45) never finishes either: [verify] refuses it as it refuses a ready_on
// task, whichever probe it has, also when the machine's own file is what adds the probe.
func TestVerifyRefusesAServerWithAReadyProbe(t *testing.T) {
	for _, probe := range []string{
		`ready_http = "http://localhost:3000/health"`,
		`ready_tcp = "localhost:5432"`,
		`ready_cmd = "pg_isready -q"`,
		"ready_on = \"up\"\nready_tcp = \"localhost:5432\"",
	} {
		dir := repo(t)
		write(t, filepath.Join(dir, File), "[verify]\ntasks = [\"test\", \"serve\"]\n"+twoTasks+"\n[tasks.serve]\ncmd = \"x\"\n"+probe+"\n")
		_, tasks, err := Verify(dir)
		if err == nil || tasks != nil || !strings.Contains(err.Error(), `"serve", which is a server`) ||
			!strings.Contains(err.Error(), "never finishes") {
			t.Errorf("%s: tasks %v, err %v", probe, tasks, err)
		}
	}
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[verify]\ntasks = [\"test\"]\n"+twoTasks)
	write(t, filepath.Join(dir, LocalFile), "[tasks.test]\nready_cmd = \"true\"\n")
	if _, tasks, err := Verify(dir); err == nil || tasks != nil || !strings.Contains(err.Error(), "a ready probe") {
		t.Errorf("a probe from the local file: tasks %v, err %v", tasks, err)
	}
}

// A verify task may carry reuse_on (#44): it stays a task that finishes, and what the Stop hook submits for it is
// keyed on its globs like `daleq run`.
func TestVerifyTaskKeepsItsReuseOn(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ncmd = \"go test ./...\"\nreuse_on = [\"**/*.go\", \"go.mod\"]\n")
	if _, tasks, err := Verify(dir); err != nil || !reflect.DeepEqual(tasks, []string{"test"}) {
		t.Fatalf("%v %v", tasks, err)
	}
	r := model.Request{Cwd: dir, Task: "test"}
	if a, err := Apply(&r); err != nil || !reflect.DeepEqual(r.ReuseOn, []string{"**/*.go", "go.mod"}) || !reflect.DeepEqual(a.ReuseOn, r.ReuseOn) {
		t.Fatalf("%+v %v %v", a, err, r.ReuseOn)
	}
}
