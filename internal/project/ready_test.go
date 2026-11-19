package project

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestTaskReadyProbes(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[tasks.db]\ncmd = \"postgres -D data\"\nkind = \"io\"\n"+
		"ready_tcp = \"localhost:5432\"\nready_cmd = \"pg_isready -q\"\n"+
		"[tasks.web]\ncmd = \"npm run dev\"\nready_on = \"ready in\"\nready_http = \"http://localhost:5173/\"\n")
	r := model.Request{Cwd: dir, Task: "db"}
	if _, err := Apply(&r); err != nil {
		t.Fatal(err)
	}
	if r.ReadyTCP != "localhost:5432" || r.ReadyCmd != "pg_isready -q" || r.ReadyHTTP != "" || r.ReadyOn != "" {
		t.Fatalf("%+v", r)
	}
	if r.TimeoutSec != 0 {
		t.Fatalf("a server got the project's timeout %d", r.TimeoutSec) // as with ready_on: check-ins instead
	}
	// What the request sets wins, key by key; the task's other checks stay.
	r = model.Request{Cwd: dir, Task: "web", ReadyHTTP: "http://localhost:8080/health"}
	if _, err := Apply(&r); err != nil {
		t.Fatal(err)
	}
	if r.ReadyHTTP != "http://localhost:8080/health" || r.ReadyOn != "ready in" {
		t.Fatalf("%+v", r)
	}
	tasks, err := Tasks(dir)
	if err != nil || len(tasks) != 2 || tasks[0].ReadyTCP != "localhost:5432" || tasks[0].ReadyCmd != "pg_isready -q" || tasks[1].ReadyHTTP == "" {
		t.Fatalf("%v %+v", err, tasks)
	}
}

func TestProbeOnlyServerSkipsTheProjectTimeout(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[defaults]\ntimeout = 900\n")
	r := model.Request{Cwd: dir, Cmd: "serve", ReadyTCP: "localhost:8080"}
	if _, err := Apply(&r); err != nil || r.TimeoutSec != 0 {
		t.Fatalf("%v, timeout %d", err, r.TimeoutSec)
	}
	r = model.Request{Cwd: dir, Cmd: "make"}
	if _, err := Apply(&r); err != nil || r.TimeoutSec != 900 {
		t.Fatalf("%v, timeout %d", err, r.TimeoutSec)
	}
}

func TestTaskReadyProbesAreCheckedWhenTheFileIsRead(t *testing.T) {
	for text, want := range map[string]string{
		"ready_http = \"localhost:3000\"":       "http:// or https://",
		"ready_http = \"http://u:p@localhost\"": "user or password",
		"ready_tcp = \"localhost\"":             "HOST:PORT",
		"ready_tcp = 5432":                      "must be a string",
		"ready_cmd = [\"pg_isready\"]":          "must be a string",
	} {
		dir := repo(t)
		write(t, filepath.Join(dir, File), "[tasks.db]\ncmd = \"postgres\"\n"+text+"\n")
		_, err := Tasks(dir)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "tasks.db.ready_") {
			t.Errorf("%s: %v", text, err)
		}
	}
	// Which hosts a probe may reach is the daemon's call at submit (its ready_hosts), not the file's.
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[tasks.db]\ncmd = \"postgres\"\nready_tcp = \"db.internal:5432\"\n")
	if _, err := Tasks(dir); err != nil {
		t.Fatal(err)
	}
}
