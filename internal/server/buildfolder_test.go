package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/buildout"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/snapshot"
)

// A job from another machine builds in a folder of its project inside daleq's folder, and may build nowhere else.
func TestJobFromAnotherMachineBuildsInsideDaleqsFolder(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	d, _ := coordinatorOnly(t, Config{})
	far := ownHomeNode(t, d, "far")
	far.Info = linuxNode("far", 4, nil)
	far.Info.Hostname = "far-host"
	stop := make(chan struct{})
	defer close(stop)
	go far.Run(stop)

	repo := gitRepoWithUntracked(t)
	snap, err := snapshot.Take(repo, blob.In(d.Paths.Root))
	if err != nil {
		t.Fatal(err)
	}
	r := model.Request{Cmd: `mkdir -p "$CARGO_TARGET_DIR/debug" && echo built > "$CARGO_TARGET_DIR/debug/app" && echo "$DALEQ_BUILD"`,
		Cwd: repo, Key: "-", Snapshot: snap, OriginHost: "near-host"}
	v, _ := d.Submit(r)
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded {
		t.Fatalf("%s: %s\n%s", v.State, v.KillReason, v.Tail)
	}
	build := buildout.ForProject(far.Paths, snapshot.Key(snap))
	if !strings.Contains(v.Tail, build) {
		t.Fatalf("DALEQ_BUILD is not %s:\n%s", build, v.Tail)
	}
	if _, err := os.Stat(filepath.Join(build, "cargo", "debug", "app")); err != nil {
		t.Fatalf("Cargo did not build in the build folder: %v", err)
	}
	waitFor(t, "the job let go of its build folder", func() bool {
		left, _ := os.ReadDir(filepath.Join(build, ".users"))
		return len(left) == 0
	})

	r.Cmd = `export CARGO_TARGET_DIR=$HOME/forge-target/a; cargo test`
	v, _ = d.Submit(r)
	if v = waitDone(t, d, v.ID); v.State != model.Failed || !strings.Contains(v.KillReason, "only inside daleq's folder") {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
}
