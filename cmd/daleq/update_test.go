package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/selfupdate"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

func sumOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// updateRig stands in for everything an update touches outside the test: a release server with a binary for this
// machine and for linux/amd64, a file that plays the installed daleq, and no gh, no real binary to run and no
// daemon to restart. It returns the installed file and what counts the restarts.
func updateRig(t *testing.T, tag string) (target string, restarts *int) {
	t.Helper()
	assets := map[string]string{"daleq_linux_amd64": "new daleq for linux"}
	assets[selfupdate.LocalAsset()] = "new daleq for here" // on linux/amd64 the two are one
	var sums strings.Builder
	for name, body := range assets {
		sums.WriteString(sumOf(body) + "  " + name + "\n")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/tag/"+tag, http.StatusFound) })
	mux.HandleFunc("/download/"+tag+"/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/download/"+tag+"/")
		switch body, ok := assets[name]; {
		case name == "SHA256SUMS":
			w.Write([]byte(sums.String()))
		case ok:
			w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("DALEQ_RELEASE_URL", srv.URL)

	target = filepath.Join(t.TempDir(), "daleq"+filepath.Ext(selfupdate.LocalAsset()))
	if err := os.WriteFile(target, []byte("old daleq"), 0o755); err != nil {
		t.Fatal(err)
	}
	n := 0
	oldTarget, oldTerm, oldRestart, oldAttest, oldRuns := updateTarget, updateAtTerm, updateRestart, selfupdate.Attest, selfupdate.Runs
	updateTarget = func() (string, error) { return target, nil }
	updateAtTerm = func() bool { return false }
	updateRestart = func(store.Paths, string) error { n++; return nil }
	selfupdate.Attest = func(context.Context, string) error { return selfupdate.ErrNoGh }
	selfupdate.Runs = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() {
		updateTarget, updateAtTerm, updateRestart, selfupdate.Attest, selfupdate.Runs = oldTarget, oldTerm, oldRestart, oldAttest, oldRuns
	})
	return target, &n
}

func installed(t *testing.T, target string) string {
	t.Helper()
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestUpdateAsksBeforeItChangesAnything(t *testing.T) {
	t.Setenv("DALEQ_HOME", t.TempDir())
	target, _ := updateRig(t, "v9.9.9")

	// The plan alone.
	code, out, errOut := runCLI(t, "update", "--dry-run")
	if code != 0 || !strings.Contains(out, "daleq "+server.Version+" -> 9.9.9 on this machine") || installed(t, target) != "old daleq" {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	// Nobody to ask (an agent's shell): refused, and nothing downloaded.
	code, out, errOut = runCLI(t, "update")
	if code != 64 || !strings.Contains(errOut, "needs the user's agreement") || installed(t, target) != "old daleq" {
		t.Fatalf("without a terminal: %d %q %q", code, out, errOut)
	}
	// At a terminal, anything but yes leaves it.
	updateAtTerm = func() bool { return true }
	updateStdin = strings.NewReader("\n")
	t.Cleanup(func() { updateStdin = os.Stdin })
	if code, _, _ = runCLI(t, "update"); code != 64 || installed(t, target) != "old daleq" {
		t.Fatalf("an empty answer updated: exit %d", code)
	}
	updateStdin = strings.NewReader("y\n")
	code, out, errOut = runCLI(t, "update")
	if code != 0 || installed(t, target) != "new daleq for here" || !strings.Contains(out, "Update? [y/N]") ||
		!strings.Contains(out, "build provenance not checked") || !strings.Contains(out, "restart Claude Code") {
		t.Fatalf("after yes: %d %q %q", code, out, errOut)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".daleq-update-*")); len(left) != 0 {
		t.Errorf("downloads left behind: %v", left)
	}
}

func TestUpdateRefusesWhatFailsItsChecks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DALEQ_HOME", home)
	target, _ := updateRig(t, "v9.9.9")

	// A node's order: the binary comes from the coordinator, never from the release. Here there is no coordinator.
	code, _, errOut := runCLI(t, "update", "v9.9.9", "--yes", "--sha256", sumOf("new daleq for here"), "--report", "u1")
	if code == 0 || !strings.Contains(errOut, "from the coordinator") || installed(t, target) != "old daleq" {
		t.Fatalf("%d %q", code, errOut)
	}
	var r server.UpdateReport
	if err := store.ReadJSON(filepath.Join(home, "update.json"), &r); err != nil || r.ID != "u1" || r.State != server.UpdateFailed || r.Error == "" {
		t.Fatalf("%+v %v", r, err)
	}
	// A coordinator that sends something else than it named: refused, and nothing is left behind.
	oldBlob := coordinatorBlob
	t.Cleanup(func() { coordinatorBlob = oldBlob })
	var asked []string
	coordinatorBlob = func(_ store.Paths, sha string) (io.ReadCloser, error) {
		asked = append(asked, sha)
		return io.NopCloser(strings.NewReader("a binary from the coordinator")), nil
	}
	code, _, errOut = runCLI(t, "update", "v9.9.9", "--yes", "--sha256", sumOf("another binary"), "--report", "u2")
	if code == 0 || !strings.Contains(errOut, "not the "+sumOf("another binary")) || installed(t, target) != "old daleq" {
		t.Fatalf("a blob with another checksum: %d %q", code, errOut)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".daleq-update-*")); len(left) != 0 {
		t.Errorf("a refused binary was left behind: %v", left)
	}
	// What it named: installed, with the news that it is done.
	want := sumOf("a binary from the coordinator")
	code, out, errOut := runCLI(t, "update", "v9.9.9", "--yes", "--sha256", want, "--report", "u3")
	if code != 0 || installed(t, target) != "a binary from the coordinator" || !strings.Contains(out, "from the cluster's coordinator") ||
		!strings.Contains(out, "from the coordinator, which checked it") || asked[len(asked)-1] != want {
		t.Fatalf("the coordinator's binary: %d %q %q", code, out, errOut)
	}
	if err := store.ReadJSON(filepath.Join(home, "update.json"), &r); err != nil || r.ID != "u3" || r.State != server.UpdateDone {
		t.Fatalf("%+v %v", r, err)
	}
	os.WriteFile(target, []byte("old daleq"), 0o755)
	// A binary that does not run as that version never replaces the one that works.
	selfupdate.Runs = func(context.Context, string, string) error { return os.ErrInvalid }
	if code, _, _ := runCLI(t, "update", "--yes"); code == 0 || installed(t, target) != "old daleq" {
		t.Fatalf("a binary that does not run was installed (exit %d)", code)
	}
	// A release that does not exist, and a tag that is none.
	if code, _, _ := runCLI(t, "update", "v1.2.3", "--yes"); code != 4 {
		t.Errorf("an unknown release: exit %d", code)
	}
	if code, _, _ := runCLI(t, "update", "../../x", "--yes"); code != 64 {
		t.Errorf("a tag that is none: exit %d", code)
	}
	// The same version: nothing to do, unless forced.
	selfupdate.Runs = func(context.Context, string, string) error { return nil }
	if code, out, _ := runCLI(t, "update", "v"+server.Version, "--yes"); code != 0 || !strings.Contains(out, "already") {
		t.Errorf("the version it has: %d %q", code, out)
	}
}

// A node starts one update per order, says no when its config says so, and keeps the news across its restart.
func TestNodeUpdaterRunsAnOrderOnce(t *testing.T) {
	paths := store.Paths{Root: t.TempDir()}
	var started []server.UpdateOrder
	u := &nodeUpdater{paths: paths, logf: func(string, ...any) {}, start: func(o server.UpdateOrder) error {
		started = append(started, o)
		return nil
	}}
	if u.report() != nil {
		t.Fatal("news before any order")
	}
	o := server.UpdateOrder{ID: "u1", Tag: "v9.9.9", SHA256: "aa"}
	u.order(o)
	u.order(o) // every sync repeats it until the node's version changes
	if len(started) != 1 || u.report() == nil || u.report().State != server.UpdateStarted {
		t.Fatalf("%+v %+v", started, u.report())
	}
	// The daemon that comes back after a failed attempt does not try the same order again.
	writeUpdateReport(paths, server.UpdateReport{ID: "u1", Tag: "v9.9.9", State: server.UpdateFailed, Error: "x"})
	again := &nodeUpdater{paths: paths, logf: func(string, ...any) {}, start: u.start}
	again.order(o)
	if len(started) != 1 {
		t.Fatalf("the order ran again after a restart: %+v", started)
	}
	again.order(server.UpdateOrder{ID: "u2", Tag: "v9.9.9", SHA256: "aa"}) // the user asked again
	if len(started) != 2 {
		t.Fatalf("a new order did not run: %+v", started)
	}
	// A tag that is no release never reaches a command line.
	again.order(server.UpdateOrder{ID: "u3", Tag: "v1; rm -rf /", SHA256: "aa"})
	if r := again.report(); len(started) != 2 || r == nil || r.ID != "u3" || r.State != server.UpdateFailed {
		t.Fatalf("%+v %+v", started, r)
	}
	off := &nodeUpdater{paths: store.Paths{Root: t.TempDir()}, off: true, logf: func(string, ...any) {}, start: u.start}
	off.order(o)
	if r := off.report(); len(started) != 2 || r == nil || r.State != server.UpdateRefused {
		t.Fatalf("a node with updates off: %+v %+v", started, r)
	}
}

// The whole of `daleq cluster update` on a coordinator with three nodes: one that updates, one that cannot, and
// one that is not named.
func TestClusterUpdate(t *testing.T) {
	suptest.Attach(t)
	root, err := os.MkdirTemp("", "tu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("DALEQ_HOME", root)
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	paths := store.Paths{Root: root}
	if _, err := cluster.Init(paths, "coord", "127.0.0.1:0", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	d, err := server.New(paths, server.Config{PollMillis: 30}, func(p store.Paths, id string) (int, error) {
		go suptest.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond})
		return os.Getpid(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.NodeID, d.ClusterPort = "coord", "1"
	d.SignalSupervisor = func(int) {}
	l, err := d.Serve(paths.Socket())
	if err != nil {
		t.Fatal(err)
	}
	d.Start()
	t.Cleanup(func() { l.Close(); d.Stop() })
	target, restarts := updateRig(t, "v9.9.9")

	// The nodes: each syncs as a real one does, and acts on the order it is handed.
	var mu sync.Mutex
	orders := map[string]server.UpdateOrder{}
	stop := make(chan struct{})
	var nodes sync.WaitGroup
	node := func(id string, act func(o server.UpdateOrder, version *string) *server.UpdateReport) {
		nodes.Add(1)
		go func() {
			defer nodes.Done()
			version := "1.0.0"
			var news *server.UpdateReport
			for {
				res := d.Sync(server.SyncRequest{Node: server.NodeInfo{ID: id, OS: "linux", Arch: "amd64", Version: version}, Update: news})
				if o := res.Update; o != nil {
					mu.Lock()
					orders[id] = *o
					mu.Unlock()
					news = act(*o, &version)
				}
				select {
				case <-stop:
					return
				case <-time.After(40 * time.Millisecond):
				}
			}
		}()
	}
	node("fedora", func(o server.UpdateOrder, version *string) *server.UpdateReport {
		*version = selfupdate.Version(o.Tag)
		return nil
	})
	node("locked", func(o server.UpdateOrder, _ *string) *server.UpdateReport {
		return &server.UpdateReport{ID: o.ID, Tag: o.Tag, State: server.UpdateFailed, Error: "cannot write next to its own binary"}
	})
	node("other", func(server.UpdateOrder, *string) *server.UpdateReport { return nil })
	t.Cleanup(func() { close(stop); nodes.Wait() })
	for deadline := time.Now().Add(5 * time.Second); len(d.Nodes()) < 4 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}

	var out, errOut bytes.Buffer
	run := func(args ...string) int {
		out.Reset()
		errOut.Reset()
		code, err := clusterUpdate(paths, args, &out, &errOut)
		if err != nil {
			errOut.WriteString(err.Error())
		}
		return code
	}
	// Without the user's word: the plan is shown and nothing happens.
	if code := run("v9.9.9", "--node", "fedora", "--node", "locked", "--node", "coord"); code != 64 || len(orders) != 0 || *restarts != 0 {
		t.Fatalf("without --yes: %d\n%s%s", code, out.String(), errOut.String())
	}
	if code := run("v9.9.9", "--node", "nobody", "--yes"); code != 64 || !strings.Contains(errOut.String(), "no node nobody") {
		t.Fatalf("an unknown node: %d %s", code, errOut.String())
	}

	code := run("v9.9.9", "--node", "fedora", "--node", "locked", "--node", "coord", "--yes", "--timeout", "20")
	text := out.String()
	for _, want := range []string{
		"fedora", "1.0.0 -> 9.9.9",
		"(this machine, last)",
		"daleq_linux_amd64 of v9.9.9: checksum checked",
		"updated to 9.9.9",
		"not updated: cannot write next to its own binary",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the output lacks %q", want)
		}
	}
	if code != 1 { // one node failed
		t.Errorf("exit %d", code)
	}
	if t.Failed() {
		t.Logf("output:\n%s%s", text, errOut.String())
	}
	mu.Lock()
	forLinux := "new daleq for linux"
	if selfupdate.LocalAsset() == "daleq_linux_amd64" {
		forLinux = "new daleq for here"
	}
	if o := orders["fedora"]; o.Tag != "v9.9.9" || o.SHA256 != sumOf(forLinux) {
		t.Errorf("fedora's order: %+v", o)
	}
	if _, told := orders["other"]; told {
		t.Error("a node that was not named was told to update")
	}
	mu.Unlock()
	// The node's binary is in the coordinator's blob store under its checksum, which is all the node is told.
	if !blob.In(root).Has(sumOf(forLinux)) {
		t.Error("the node's binary is not in the coordinator's blob store")
	}
	if installed(t, target) != "new daleq for here" || *restarts != 1 {
		t.Errorf("this machine: binary %q, %d restarts", installed(t, target), *restarts)
	}
	// The offer is withdrawn: the node that failed is not told again.
	mu.Lock()
	delete(orders, "locked")
	mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	if _, again := orders["locked"]; again {
		t.Error("the offer was still handed out after the command ended")
	}
	mu.Unlock()

}
