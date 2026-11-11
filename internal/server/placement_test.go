//go:build !windows

package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/snapshot"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

// twoNodes is a coordinator without a node of its own and two own-home nodes with the given infos, syncing.
func twoNodes(t *testing.T, a, b NodeInfo) (*Daemon, *NodeAgent, *NodeAgent) {
	t.Helper()
	d, _ := coordinatorOnly(t, Config{})
	na, nb := ownHomeNode(t, d, a.ID), ownHomeNode(t, d, b.ID)
	na.Info, nb.Info = a, b
	na.Info.Home, nb.Info.Home = "", ""
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go na.Run(stop)
	go nb.Run(stop)
	waitFor(t, "both nodes", func() bool {
		ns := d.Nodes()
		return len(ns) == 2 && ns[0].CPUBudget > 0 && ns[1].CPUBudget > 0
	})
	return d, na, nb
}

func linuxNode(id string, budget int, caps map[string]string) NodeInfo {
	return NodeInfo{ID: id, OS: "linux", Arch: "amd64", CPUBudget: budget, IOSlots: 4, Caps: caps, CapsKnown: true}
}

func TestLeastLoadedNodeAndWaitingReason(t *testing.T) {
	d, _, _ := twoNodes(t, linuxNode("a", 2, nil), linuxNode("b", 2, nil))
	var ids []string
	for i := 0; i < 3; i++ {
		r := req(t, "sleep 2")
		r.Weight = 2
		v, err := d.Submit(r)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	waitFor(t, "two running", func() bool {
		a, _ := d.Status(ids[0])
		b, _ := d.Status(ids[1])
		return a.State == model.Running && b.State == model.Running
	})
	a, _ := d.Status(ids[0])
	b, _ := d.Status(ids[1])
	if a.Node == b.Node {
		t.Fatalf("both on %s: the least loaded node should take the second", a.Node)
	}
	c, _ := d.Status(ids[2])
	if c.State != model.Queued || !strings.Contains(c.Waiting, "cpu 2/2") {
		t.Fatalf("third: %s, waiting %q", c.State, c.Waiting)
	}
	if v := waitDone(t, d, ids[2]); v.State != model.Succeeded {
		t.Fatal(v.State)
	}
}

func TestNeedsImpossibleInstallOrWait(t *testing.T) {
	d, _, _ := twoNodes(t, linuxNode("a", 4, map[string]string{"go": "1.23.2"}), linuxNode("b", 4, map[string]string{}))
	submit := func(mod func(*model.Request)) (model.View, error) {
		r := req(t, "echo hi")
		mod(&r)
		return d.Submit(r)
	}
	if _, err := submit(func(r *model.Request) { r.Needs = []string{"xcode"} }); err == nil ||
		!strings.Contains(err.Error(), "impossible in this cluster") || !strings.Contains(err.Error(), "xcode cannot exist on linux") {
		t.Fatalf("xcode on linux nodes: %v", err)
	}
	if _, err := submit(func(r *model.Request) { r.Needs = []string{"go>=1.99"} }); err == nil ||
		!strings.Contains(err.Error(), "install go>=1.99 on a (it has go 1.23.2)") {
		t.Fatalf("newer go: %v", err)
	}
	if _, err := submit(func(r *model.Request) { r.OS = "windows" }); err == nil || !strings.Contains(err.Error(), "impossible") {
		t.Fatalf("windows job: %v", err)
	}
	v, err := submit(func(r *model.Request) { r.Needs = []string{"go>=1.23"} })
	if err != nil {
		t.Fatal(err)
	}
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Node != "a" {
		t.Fatalf("go job: %s on %q", v.State, v.Node)
	}
	v, _ = submit(func(r *model.Request) { r.Node = "b" })
	if v = waitDone(t, d, v.ID); v.Node != "b" {
		t.Fatalf("pinned job ran on %q", v.Node)
	}
}

func TestJobWaitsWhileNodeDetects(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	na, nb := ownHomeNode(t, d, "a"), ownHomeNode(t, d, "b")
	na.Info = linuxNode("a", 4, nil)
	na.Info.CapsKnown = false
	nb.Info = linuxNode("b", 4, nil)
	na.SyncOnce()
	nb.SyncOnce()
	r := req(t, "echo hi")
	r.Needs = []string{"git"}
	v, err := d.Submit(r) // b knows it has no git (install), a has not reported yet: wait for a
	if err != nil {
		t.Fatal(err)
	}
	na.SyncOnce()
	if s, _ := d.Status(v.ID); s.State != model.Queued || !strings.Contains(s.Waiting, "has not reported its tools") {
		t.Fatalf("%s %q", s.State, s.Waiting)
	}
	na.Info.Caps, na.Info.CapsKnown = map[string]string{"git": "2.45"}, true // detection finished
	stop := make(chan struct{})
	defer close(stop)
	go na.Run(stop)
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Node != "a" {
		t.Fatalf("%s on %q: %s", v.State, v.Node, v.KillReason)
	}
}

func TestLockScopes(t *testing.T) {
	d, _, _ := twoNodes(t, linuxNode("a", 4, nil), linuxNode("b", 4, nil))
	run := func(scope string) (model.View, model.View) {
		var vs []model.View
		for _, node := range []string{"a", "b"} {
			r := req(t, "sleep 1")
			r.Node, r.Locks = node, []model.Lock{{Name: "deploy", Scope: scope}}
			v, err := d.Submit(r)
			if err != nil {
				t.Fatal(err)
			}
			vs = append(vs, v)
		}
		time.Sleep(300 * time.Millisecond)
		x, _ := d.Status(vs[0].ID)
		y, _ := d.Status(vs[1].ID)
		waitDone(t, d, vs[0].ID)
		waitDone(t, d, vs[1].ID)
		return x, y
	}
	if x, y := run(model.ScopeNode); x.State != model.Running || y.State != model.Running {
		t.Fatalf("node-scope locks on two nodes: %s, %s", x.State, y.State)
	}
	if x, y := run(model.ScopeCluster); x.State == model.Running && y.State == model.Running {
		t.Fatal("a cluster-scope lock was held on two nodes at once")
	}
}

// A request prepared on another machine is not checked against the coordinator's disk.
func TestPreparedElsewhereSkipsLocalChecks(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	_, err := d.Submit(model.Request{Cmd: "true", Cwd: "/no/such/dir/on/the/coordinator", Key: "-", Prepared: true,
		Origin: "far-away", OriginHost: "far-away"})
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if _, err := d.Submit(model.Request{Cmd: "true", Cwd: "/no/such/dir/on/the/coordinator", Key: "-"}); err == nil {
		t.Fatal("an unprepared request with a missing cwd was accepted")
	}
}

// gitRepoWithUntracked makes a repository with one commit and an untracked file, and returns its path.
func gitRepoWithUntracked(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"git", "init", "-q"},
		{"sh", "-c", "echo committed > a.txt && git add a.txt"},
		{"git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "one"},
		{"sh", "-c", "echo untracked > new.txt"},
	} {
		c := exec.Command(args[0], args[1:]...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	return dir
}

// A job whose files are on another machine runs on a node there in a checkout of its snapshot.
func TestSnapshotJobRunsOnAnotherMachine(t *testing.T) {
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
	r := model.Request{Cmd: "cat a.txt new.txt; pwd", Cwd: repo, Key: "-", Snapshot: snap, OriginHost: "near-host"}
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded || v.Node != "far" {
		t.Fatalf("%s on %q: %s\n%s", v.State, v.Node, v.KillReason, v.Tail)
	}
	if !strings.Contains(v.Tail, "committed") || !strings.Contains(v.Tail, "untracked") ||
		!strings.Contains(v.Tail, filepath.Join(far.Paths.Root, "work")) || !strings.Contains(v.Tail, "checked out") {
		t.Fatalf("not run in a checkout of the snapshot:\n%s", v.Tail)
	}
	waitFor(t, "worktree removed", func() bool {
		_, err := os.Stat(filepath.Join(far.Paths.Root, "work", v.ID))
		return os.IsNotExist(err)
	})

	// The same job with --here cannot go there.
	r.Here = true
	if _, err := d.Submit(r); err == nil || !strings.Contains(err.Error(), "--here") {
		t.Fatalf("--here job: %v", err)
	}
	// A snapshot whose commit is nowhere fails with the reason.
	bad := *snap
	bad.Head, bad.Bundle, bad.Remote = strings.Repeat("ab", 20), "", ""
	r.Here, r.Snapshot = false, &bad
	v, _ = d.Submit(r)
	if v = waitDone(t, d, v.ID); v.State != model.Failed || !strings.Contains(v.KillReason, "checkout") {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
}

func TestAutoKeyIncludesPlacementAndWindowsCwd(t *testing.T) {
	a := model.Request{Cmd: "uname -sm", Cwd: "/w", OS: "linux"}
	b := a
	b.OS = "darwin"
	if autoKey(a) == autoKey(b) {
		t.Fatal("the same command for another OS shares a key")
	}
	for p, want := range map[string]bool{`C:\Users\x`: true, `c:/x`: true, `\\server\share`: true, "/x": true, `x\y`: false, "C:": false} {
		if absAnywhere(p) != want {
			t.Errorf("absAnywhere(%q) = %v", p, !want)
		}
	}
}

// A snapshot that needs its remote avoids a node known to be unable to fetch it, and says why when only such
// nodes are left.
func TestGitAccessLearnedSteersSnapshots(t *testing.T) {
	a, b := linuxNode("a", 4, nil), linuxNode("b", 4, nil)
	a.Hostname, b.Hostname = "host-a", "host-b"
	a.Access = map[string]bool{"git:github.com/o/r.git": false}
	d, _, _ := twoNodes(t, a, b)
	r := req(t, "true")
	r.OriginHost, r.OriginOS = "elsewhere", "darwin"
	r.Snapshot = &model.Snapshot{Remote: "https://github.com/o/r.git", Head: strings.Repeat("1", 40), Rel: "."}
	d.mu.Lock()
	var fits []string
	for _, n := range d.nodesLocked() {
		if k, _ := d.staticFit(n, r); k == fits_ {
			fits = append(fits, n.id)
		}
	}
	d.mu.Unlock()
	if len(fits) != 1 || fits[0] != "b" {
		t.Fatalf("fits on %v, want only b", fits)
	}
	r.Node = "a"
	if _, err := d.Submit(r); err == nil || !strings.Contains(err.Error(), "could not fetch https://github.com/o/r.git last time") {
		t.Fatalf("%v", err)
	}
	r.Snapshot.Full = true // with all of its history, no node needs the remote
	r.Node = "a"
	d.mu.Lock()
	k, why := d.staticFit(d.nodesLocked()[0], r)
	d.mu.Unlock()
	if k != fits_ {
		t.Fatalf("full snapshot on a: %v %s", k, why)
	}
}

const fits_ = fits

// A job runs with the submitter's PATH only on the submitter's machine: elsewhere that PATH names tools that are not
// there (a Windows PATH on a Mac), so the node's own applies.
func TestSubmitterPathStaysOnItsMachine(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	a := ownHomeNode(t, d, "far")
	a.Info.Hostname, a.Info.OS = "far-host", "linux"
	a.Launch = func(store.Paths, string) (int, error) { return 1, nil }
	path := func(id, host, goos string) string {
		a.start(StartOrder{ID: id, Spec: supervisor.Spec{Cmd: "true", Path: "/submitter/bin"}, OriginHost: host, OriginOS: goos})
		var spec supervisor.Spec
		if err := store.ReadJSON(a.Paths.Spec(id), &spec); err != nil {
			t.Fatal(err)
		}
		return spec.Path
	}
	if p := path("j1", "mac", "darwin"); p != "" {
		t.Fatalf("another machine's PATH reached the node: %q", p)
	}
	if p := path("j2", "far-host", "windows"); p != "" {
		t.Fatalf("WSL's Windows host is another machine: %q", p)
	}
	if p := path("j3", "far-host.lan", "linux"); p != "/submitter/bin" {
		t.Fatalf("the submitter's own machine lost its PATH: %q", p)
	}
}

// A submit forwarded by another node is not probed with its PATH on the coordinator: that would find none of the
// tools the cluster's nodes report, and refuse the job as needing an install.
func TestRemoteSubmitIsNotProbedWithItsPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	d := newDaemon(t, Config{})
	r := req(t, "true")
	r.Origin, r.Path, r.Needs = "win", t.TempDir(), []string{"git"} // a PATH with nothing in it
	if _, err := d.Submit(r); err != nil {
		t.Fatalf("refused on the submitter's PATH: %v", err)
	}
}

// A one-string command written for sh does not land where cmd.exe would run it, nor the reverse.
func TestShellFamilyKeepsCommandsOnTheirShell(t *testing.T) {
	win := linuxNode("w", 4, nil)
	win.OS = "windows"
	d, _, _ := twoNodes(t, linuxNode("l", 4, nil), win)
	for fam, want := range map[string]string{"sh": "l", "cmd": "w"} {
		for i := 0; i < 3; i++ { // the least loaded node would otherwise alternate
			r := req(t, "echo a; echo b")
			r.ShellFamily = fam
			v, err := d.Submit(r)
			if err != nil {
				t.Fatal(err)
			}
			if v = waitDone(t, d, v.ID); v.Node != want {
				t.Fatalf("%s command ran on %s", fam, v.Node)
			}
		}
	}
	r := req(t, "echo a; echo b")
	r.ShellFamily, r.Node = "sh", "w"
	if _, err := d.Submit(r); err == nil || !strings.Contains(err.Error(), "written for sh") {
		t.Fatalf("sh command pinned to a Windows node: %v", err)
	}
	r = req(t, "echo a; echo b")
	r.ShellFamily, r.Shell = "sh", "sh" // a named shell decides by itself
	if _, err := d.Submit(r); err != nil {
		t.Fatal(err)
	}
}
