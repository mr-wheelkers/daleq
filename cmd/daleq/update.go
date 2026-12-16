package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/selfupdate"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Updating daleq from a published release: `daleq update` for this machine, `daleq cluster update` for every
// machine of a cluster. Neither runs unless the user asked, and both ask again before they change anything.

// What tests replace: the binary an update installs over, who answers the question, and how the daemon comes back.
var (
	updateTarget  = selfupdate.Target
	updateStdin   = io.Reader(os.Stdin)
	updateAtTerm  = func() bool { return isConsole(os.Stdin) }
	updateRestart = restartOnNewBinary
	// coordinatorBlob opens a blob of the cluster's coordinator, for a node.
	coordinatorBlob = func(paths store.Paths, sha string) (io.ReadCloser, error) {
		ccfg, err := cluster.Load(paths)
		if err != nil || ccfg.Role != cluster.Node {
			return nil, fmt.Errorf("this machine is not a node of a cluster")
		}
		tlsCfg, err := cluster.ClientTLS(paths)
		if err != nil {
			return nil, fmt.Errorf("cluster certificate: %w", err)
		}
		open := func(addr string) (io.ReadCloser, error) {
			return client.Coordinator{Client: client.Client{Paths: paths, Remote: client.NewRemote(addr, tlsCfg)}}.Blob(sha)
		}
		known := append([]string{ccfg.Coordinator, ccfg.Joined}, cluster.LoadPeers(paths)...)
		ask := func() []string {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return cluster.Discover(ctx, ccfg.CAFingerprint, cluster.Port(ccfg.Coordinator), 2*time.Second)
		}
		var cfg server.Config
		if _ = store.ReadJSON(paths.Config(), &cfg); cfg.Discovery == "off" {
			ask = nil
		}
		return blobFromAny(known, ask, open)
	}
)

// blobFromAny opens a blob at the first of the coordinator's addresses that serves it. The daemon of a node may
// be talking to the coordinator over a connection it opened earlier, while the address saved for it no longer
// leads there (a name that stopped resolving, an address the router gave to something else). So the updater tries
// what the node knows, in the order the node itself looks: the saved address, the one it joined with, the other
// members' addresses, and then whoever answers for this cluster on the local network (ask; nil = do not ask).
// Every one of them has to prove itself with the cluster's certificate before it is read from.
func blobFromAny(known []string, ask func() []string, open func(addr string) (io.ReadCloser, error)) (io.ReadCloser, error) {
	tried := map[string]bool{}
	var first error
	try := func(addrs []string) io.ReadCloser {
		for _, a := range addrs {
			if a == "" || tried[a] {
				continue
			}
			tried[a] = true
			rc, err := open(a)
			if err == nil {
				return rc
			}
			if first == nil {
				first = err
			}
		}
		return nil
	}
	if rc := try(known); rc != nil {
		return rc, nil
	}
	if ask != nil {
		if rc := try(ask()); rc != nil {
			return rc, nil
		}
	}
	if first == nil {
		return nil, fmt.Errorf("this machine knows no address of its coordinator")
	}
	if len(tried) > 1 {
		return nil, fmt.Errorf("%w (and none of the %d other addresses this machine knows for the coordinator served it)", first, len(tried)-1)
	}
	return nil, first
}

// confirmUpdate asks question and reads the answer. Agreeing is the user's: without a terminal nobody is there to
// ask, and only --yes (typed by them, or allowed by them to an agent) stands in.
func confirmUpdate(question string, yes bool, stdout io.Writer) error {
	if yes {
		return nil
	}
	if !updateAtTerm() {
		return usageError{"an update needs the user's agreement: run it in a terminal and answer, or pass --yes"}
	}
	fmt.Fprintf(stdout, "%s [y/N] ", question)
	line, _ := bufio.NewReader(updateStdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return usageError{"not updated"}
}

// resolveTag is the release an update installs: the one named, or the newest.
func resolveTag(ctx context.Context, pos []string) (string, error) {
	if len(pos) == 0 {
		return selfupdate.Latest(ctx)
	}
	tag := pos[0]
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if !selfupdate.ValidTag(tag) {
		return "", usageError{fmt.Sprintf("%q is not a release (v1.2.3)", pos[0])}
	}
	return tag, nil
}

func provenanceNote(c selfupdate.Checked) string {
	if c.Attested {
		return "checksum and build provenance checked"
	}
	return "checksum checked; build provenance not checked: gh is not installed, not signed in or too old here"
}

// fromRelease is the binary of tag for this machine, downloaded from the release and checked.
func fromRelease(ctx context.Context, tag string, sums map[string]string) func(dir string) (selfupdate.Checked, string, error) {
	return func(dir string) (selfupdate.Checked, string, error) {
		c, err := selfupdate.Fetch(ctx, tag, selfupdate.LocalAsset(), dir, sums)
		return c, provenanceNote(c), err
	}
}

// fromCoordinator is the binary a node's coordinator downloaded and checked for it: the blob named by its
// checksum. The node needs neither GitHub nor gh; it checks that what arrived is what was named.
func fromCoordinator(paths store.Paths, sha string) func(dir string) (selfupdate.Checked, string, error) {
	return func(dir string) (selfupdate.Checked, string, error) {
		rc, err := coordinatorBlob(paths, sha)
		if err != nil {
			return selfupdate.Checked{}, "", fmt.Errorf("fetching the binary from the coordinator: %w", err)
		}
		defer rc.Close()
		file, sum, err := selfupdate.Save(rc, dir, strings.HasSuffix(selfupdate.LocalAsset(), ".exe"))
		if err != nil {
			return selfupdate.Checked{}, "", fmt.Errorf("fetching the binary from the coordinator: %w", err)
		}
		if !strings.EqualFold(sum, sha) {
			os.Remove(file)
			return selfupdate.Checked{}, "", fmt.Errorf("the coordinator sent a binary with checksum %s, not the %s it named", sum, sha)
		}
		return selfupdate.Checked{File: file, Sum: sum}, "from the coordinator, which checked it; its checksum matches", nil
	}
}

// installRelease gets tag's binary for this machine from fetch, sees that it runs as that version, puts it in
// place of the running one and brings the daemon back on it.
func installRelease(ctx context.Context, paths store.Paths, tag string, fetch func(dir string) (selfupdate.Checked, string, error), stdout io.Writer) error {
	target, err := updateTarget()
	if err != nil {
		return err
	}
	c, note, err := fetch(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer os.Remove(c.File) // still there only when it was not installed
	if err := selfupdate.Runs(ctx, c.File, selfupdate.Version(tag)); err != nil {
		return err
	}
	running := proc.LockHeld(paths.DaemonLock())
	if err := selfupdate.Install(c.File, target); err != nil {
		return fmt.Errorf("replacing %s: %w (update it the way it was installed)", target, err)
	}
	fmt.Fprintf(stdout, "installed daleq %s at %s (%s)\n", selfupdate.Version(tag), target, note)
	if running {
		if err := updateRestart(paths, target); err != nil {
			fmt.Fprintf(stdout, "the daemon still runs the old binary: %v; daleq stop, and the next call starts the new one\n", err)
		} else {
			fmt.Fprintln(stdout, "restarted the daemon on it; running jobs keep going")
		}
	}
	return nil
}

// restartOnNewBinary stops this home's daemon and starts it again from target. Not through this process: it is
// the old binary, and what it would start is itself.
func restartOnNewBinary(paths store.Paths, target string) error {
	if _, err := stopDaemon(paths, 10*time.Second); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := proc.Hidden(exec.CommandContext(ctx, target, "ping")) // any call starts the daemon (a node's too)
	cmd.Env = append(os.Environ(), "DALEQ_HOME="+paths.Root)
	_ = cmd.Run() // a node's ping goes to the coordinator, which may be away: what counts is the daemon here
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if proc.LockHeld(paths.DaemonLock()) {
			return nil
		}
	}
	return fmt.Errorf("it did not come back (see %s)", paths.DaemonLog())
}

func updateReportFile(paths store.Paths) string { return filepath.Join(paths.Root, "update.json") }

func writeUpdateReport(paths store.Paths, r server.UpdateReport) {
	_ = store.WriteJSON(updateReportFile(paths), r)
}

const updateUsage = "usage: daleq update [TAG] [--yes] [--dry-run] [--force]"

// updateCmd is `daleq update`: this machine's daleq, from a release.
func updateCmd(paths store.Paths, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "")
	dry := fs.Bool("dry-run", false, "")
	force := fs.Bool("force", false, "")
	want := fs.String("sha256", "", "")   // a coordinator's order: the binary is its blob of this checksum
	report := fs.String("report", "", "") // a coordinator's order: its id, for the news the node sends back
	pos, err := parse(fs, args)
	if err != nil || len(pos) > 1 {
		return 64, usageError{updateUsage}
	}
	fail := func(err error) (int, error) {
		if *report != "" {
			tag := ""
			if len(pos) == 1 {
				tag = pos[0]
			}
			writeUpdateReport(paths, server.UpdateReport{ID: *report, Tag: tag, State: server.UpdateFailed, Error: err.Error()})
		}
		if _, usage := err.(usageError); usage {
			return 64, err
		}
		return 4, err
	}
	ctx := context.Background()
	tag, err := resolveTag(ctx, pos)
	if err != nil {
		return fail(err)
	}
	to := selfupdate.Version(tag)
	if to == server.Version && !*force {
		fmt.Fprintf(stdout, "daleq is %s here already (--force installs the release's binary again)\n", to)
		return 0, nil
	}
	fetch, from := fromRelease(ctx, tag, nil), selfupdate.BaseURL()+"/tag/"+tag
	if *want != "" {
		fetch, from = fromCoordinator(paths, *want), "the cluster's coordinator"
	}
	fmt.Fprintf(stdout, "daleq %s -> %s on this machine, from %s\n", server.Version, to, from)
	if *dry {
		return 0, nil
	}
	if err := confirmUpdate("Update?", *yes, stdout); err != nil {
		return fail(err)
	}
	if err := installRelease(ctx, paths, tag, fetch, stdout); err != nil {
		return fail(err)
	}
	if *report != "" {
		writeUpdateReport(paths, server.UpdateReport{ID: *report, Tag: tag, State: server.UpdateDone})
	} else {
		fmt.Fprintln(stdout, "restart Claude Code (or your agent) so that its MCP server runs the new binary too")
	}
	return 0, nil
}

// nodeUpdater is a node's side of `daleq cluster update`: it starts `daleq update` for an order the coordinator
// hands it, once per order, and keeps the news for the next syncs in update.json (the daemon restarts in between).
type nodeUpdater struct {
	paths store.Paths
	off   bool // config.json: updates = "off"
	logf  func(string, ...any)
	start func(o server.UpdateOrder) error // tests replace it

	mu   sync.Mutex
	seen map[string]bool
}

func (u *nodeUpdater) report() *server.UpdateReport {
	var r server.UpdateReport
	if store.ReadJSON(updateReportFile(u.paths), &r) != nil || r.ID == "" {
		return nil
	}
	return &r
}

func (u *nodeUpdater) order(o server.UpdateOrder) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.seen == nil {
		u.seen = map[string]bool{}
	}
	if u.seen[o.ID] {
		return
	}
	u.seen[o.ID] = true
	if r := u.report(); r != nil && r.ID == o.ID {
		return // tried before this daemon started
	}
	r := server.UpdateReport{ID: o.ID, Tag: o.Tag, State: server.UpdateStarted}
	switch {
	case u.off:
		r.State, r.Error = server.UpdateRefused, `this machine's config.json says updates = "off"`
	case !selfupdate.ValidTag(o.Tag):
		r.State, r.Error = server.UpdateFailed, fmt.Sprintf("%q is not a release tag", o.Tag)
	}
	writeUpdateReport(u.paths, r)
	if r.State != server.UpdateStarted {
		u.logf("update to %s: %s", o.Tag, r.Error)
		return
	}
	u.logf("update: the coordinator offers %s; installing it", o.Tag)
	start := u.start
	if start == nil {
		start = u.spawn
	}
	if err := start(o); err != nil {
		r.State, r.Error = server.UpdateFailed, err.Error()
		writeUpdateReport(u.paths, r)
		u.logf("update to %s: %v", o.Tag, err)
	}
}

// spawn runs `daleq update` beside the daemon, which that command stops and starts again.
func (u *nodeUpdater) spawn(o server.UpdateOrder) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(u.paths.Root, "update.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "%s update to %s\n", time.Now().UTC().Format(time.RFC3339), o.Tag)
	cmd := exec.Command(exe, "update", o.Tag, "--yes", "--sha256", o.SHA256, "--report", o.ID) // detached below
	cmd.Env = append(os.Environ(), "DALEQ_HOME="+u.paths.Root)
	cmd.Stdout, cmd.Stderr = logf, logf
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() //nolint:errcheck // reap it
	return nil
}

const clusterUpdateUsage = "usage: daleq cluster update [TAG] [--node NODE]... [--yes] [--dry-run] [--timeout SEC]"

// clusterUpdate is `daleq cluster update`, on the coordinator: every machine of the cluster (or the ones named)
// installs a release. This machine downloads and checks the binary for each of them; the nodes take theirs from
// it. The nodes first, this machine last, since an older node can talk to a newer coordinator but not the other
// way round.
func clusterUpdate(paths store.Paths, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("cluster update", flag.ContinueOnError)
	var only multi
	fs.Var(&only, "node", "")
	yes := fs.Bool("yes", false, "")
	dry := fs.Bool("dry-run", false, "")
	timeout := fs.Int("timeout", 300, "")
	pos, err := parse(fs, args)
	if err != nil || len(pos) > 1 {
		return 64, usageError{clusterUpdateUsage}
	}
	cfg, err := cluster.Load(paths)
	if err != nil || cfg.Role != cluster.Coordinator {
		return 64, usageError{"daleq cluster update runs on the coordinator (daleq update updates one machine)"}
	}
	cl := client.Client{Paths: paths, AutoStart: true}
	res, err := cl.Call(server.Request{Op: server.OpNodes})
	if err != nil {
		return 4, err
	}
	ctx := context.Background()
	tag, err := resolveTag(ctx, pos)
	if err != nil {
		if _, usage := err.(usageError); usage {
			return 64, err
		}
		return 4, err
	}
	to := selfupdate.Version(tag)

	known := map[string]bool{}
	var todo []server.NodeView // the machines to update, nodes first and this one last
	local := false
	for _, n := range res.Nodes {
		known[n.ID] = true
		if len(only) > 0 && !contains(only, n.ID) {
			continue
		}
		what := n.Version + " -> " + to
		switch {
		case n.Version == to:
			what = to + ", up to date"
		case n.Lost:
			what = n.Version + ", offline: not updated"
		case n.ID == cfg.NodeID:
			local = true
			what += "   (this machine, last)"
		default:
			todo = append(todo, n)
		}
		if n.Version == "" {
			what = strings.TrimPrefix(what, " -> ")
		}
		fmt.Fprintf(stdout, "%-20s %-15s %s\n", n.ID, n.OS+"/"+n.Arch, what)
	}
	for _, id := range only {
		if !known[id] {
			return 64, usageError{fmt.Sprintf("no node %s in this cluster (daleq cluster status lists them)", id)}
		}
	}
	count := len(todo)
	if local {
		count++
	}
	if count == 0 {
		fmt.Fprintf(stdout, "nothing to update to %s\n", tag)
		return 0, nil
	}
	if *dry {
		return 0, nil
	}
	machines := "machines"
	if count == 1 {
		machines = "machine"
	}
	if err := confirmUpdate(fmt.Sprintf("Update %d %s to daleq %s? This machine downloads the binaries from %s and hands them to the nodes.", count, machines, to, selfupdate.BaseURL()), *yes, stdout); err != nil {
		return 64, err
	}

	// The release is downloaded and checked here, once for every platform a node has, and kept in this machine's
	// blob store, where the nodes fetch it by its checksum: they need neither GitHub nor gh.
	sums, err := selfupdate.Sums(ctx, tag)
	if err != nil {
		return 4, err
	}
	tmp, err := os.MkdirTemp("", "daleq-update-")
	if err != nil {
		return 4, err
	}
	defer os.RemoveAll(tmp)
	checked := map[string]error{}
	for _, n := range todo {
		asset := selfupdate.Asset(n.OS, n.Arch)
		if _, done := checked[asset]; done {
			continue
		}
		c, err := selfupdate.Fetch(ctx, tag, asset, tmp, sums)
		if err == nil {
			var sha string
			if sha, _, err = blob.In(paths.Root).PutFile(c.File); err == nil && sha != sums[asset] {
				err = fmt.Errorf("the blob store names %s by %s, not by its checksum %s", asset, sha, sums[asset])
			}
		}
		checked[asset] = err
		if err == nil {
			fmt.Fprintf(stdout, "%s of %s: %s\n", asset, tag, provenanceNote(c))
		}
	}

	failed := 0
	pending := map[string]bool{}
	offer := server.UpdateOffer{ID: newUpdateID(), Tag: tag, Sums: sums}
	for _, n := range todo {
		if err := checked[selfupdate.Asset(n.OS, n.Arch)]; err != nil {
			fmt.Fprintf(stdout, "%-20s not updated: %v\n", n.ID, err)
			failed++
			continue
		}
		pending[n.ID] = true
		offer.Nodes = append(offer.Nodes, n.ID)
	}
	if len(pending) > 0 {
		if _, err := cl.Call(server.Request{Op: server.OpUpdate, Update: &offer}); err != nil {
			return 4, err
		}
		failed += awaitNodes(cl, offer, to, pending, time.Duration(*timeout)*time.Second, stdout)
		if _, err := cl.Call(server.Request{Op: server.OpUpdate, Update: &server.UpdateOffer{}}); err != nil {
			fmt.Fprintf(stderr, "daleq: withdrawing the offer: %v (daleq stop withdraws it too)\n", err)
		}
	}
	if local {
		if err := installRelease(ctx, paths, tag, fromRelease(ctx, tag, sums), stdout); err != nil {
			fmt.Fprintf(stdout, "%-20s not updated: %v\n", cfg.NodeID, err)
			failed++
		} else {
			fmt.Fprintf(stdout, "%-20s updated to %s\n", cfg.NodeID, to)
			fmt.Fprintln(stdout, "restart Claude Code (or your agent) on each machine so that its MCP server runs the new binary too")
		}
	}
	if failed > 0 {
		return 1, nil
	}
	return 0, nil
}

// awaitNodes prints how each node's update ended and returns how many did not end well. A node is done when it
// syncs with the new version; it has failed when it says so, or says nothing until the time is up.
func awaitNodes(cl client.Client, offer server.UpdateOffer, to string, pending map[string]bool, limit time.Duration, stdout io.Writer) int {
	failed := 0
	for deadline := time.Now().Add(limit); len(pending) > 0 && time.Now().Before(deadline); time.Sleep(time.Second) {
		res, err := cl.Call(server.Request{Op: server.OpNodes})
		if err != nil {
			continue
		}
		for _, n := range res.Nodes {
			if !pending[n.ID] {
				continue
			}
			r := n.Update
			switch {
			case n.Version == to:
				fmt.Fprintf(stdout, "%-20s updated to %s\n", n.ID, to)
			case r != nil && r.ID == offer.ID && r.State == server.UpdateRefused:
				fmt.Fprintf(stdout, "%-20s refused: %s\n", n.ID, r.Error)
				failed++
			case r != nil && r.ID == offer.ID && r.State == server.UpdateFailed:
				fmt.Fprintf(stdout, "%-20s not updated: %s\n", n.ID, r.Error)
				failed++
			default:
				continue
			}
			delete(pending, n.ID)
		}
	}
	left := make([]string, 0, len(pending))
	for id := range pending {
		left = append(left, id)
	}
	sort.Strings(left)
	for _, id := range left {
		fmt.Fprintf(stdout, "%-20s no news after %s: see update.log in daleq's home on that machine\n", id, limit)
		failed++
	}
	return failed
}

func newUpdateID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
