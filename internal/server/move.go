package server

// Moving the coordinator (PLAN phase 4, step 5). Running jobs keep running throughout: they live under their
// supervisors on their nodes, whoever coordinates.
//
// An orderly move (`daleq cluster move-coordinator NODE`): the old coordinator stops starting jobs and refuses
// submits, writes a full state snapshot (job records, pools, log mirrors, the cluster CA and its key) as a blob,
// and hands it to the target in its next sync answer (Promote). Once the target has fetched it, the old
// coordinator answers every node with Redirect and turns itself into a node of the new one. Nodes report the jobs
// they run from their own job directories (SyncRequest.Running) and resend outcomes, so nothing that finished
// during the move is lost.
//
// Only the target may fetch the full snapshot (it holds the CA key), and it is deleted once fetched.
//
// For the coordinator being gone for good, every coordinator pushes a smaller state snapshot (no logs, no CA key,
// and environment variables of jobs by name only) to all nodes every few minutes, with the addresses of all
// members (Peers). `move-coordinator NODE --force` on a
// node rebuilds a coordinator from its last snapshot and a backed-up CA key; nodes whose coordinator went quiet
// try the peers, and only a certificate the cluster CA signed for serving answers.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pack"
	"github.com/mr-wheelkers/daleq/internal/store"
)

type moveState struct {
	target    string
	advertise string
	blob      string
	done      bool // the target fetched the state: everyone is redirected
}

// MoveRequest asks the coordinator to hand its role to a node.
type MoveRequest struct {
	Node      string `json:"node"`
	Advertise string `json:"advertise,omitempty"` // host:port the new coordinator is reached at (default: its hostname, same port)
}

// stateCluster are the cluster files a state snapshot carries: the CA certificate and the membership records.
var stateCluster = []string{"ca.pem", "tokens.json", "members.json", "revoked.json", "denied.json"}

// redactedMarker is in a state snapshot whose job records lost their environment values.
const redactedMarker = "cluster/state-redacted"

// StatePatterns are the files of a coordinator's state, relative to its home.
func StatePatterns(full bool) []string {
	p := []string{"jobs/*/job.json", "pools.json"}
	for _, f := range stateCluster {
		p = append(p, "cluster/"+f)
	}
	if full {
		p = append(p, "cluster/ca.key", "jobs/*/output.log", "jobs/*/output.*.seg", "jobs/*/output.idx", "jobs/*/result.json")
	}
	return p
}

// buildState writes a state snapshot into the blob store and returns its sha.
func (d *Daemon) buildState(full bool) (string, error) {
	store := blob.In(d.Paths.Root)
	if err := os.MkdirAll(store.Root, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(store.Root, ".state-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	root, patterns := d.Paths.Root, StatePatterns(full)
	if !full {
		stage, err := d.stageRedacted()
		if stage != "" {
			defer os.RemoveAll(stage)
		}
		if err != nil {
			tmp.Close()
			return "", err
		}
		root, patterns = stage, append(patterns, redactedMarker)
	}
	if _, err := pack.PackPaths(tmp, root, patterns); err != nil {
		tmp.Close()
		return "", err
	}
	tmp.Close()
	sha, _, err := store.PutFile(tmp.Name())
	return sha, err
}

// stageRedacted lays out the periodic state snapshot in a scratch directory: job records with the values of their
// environment variables blanked (every node keeps this snapshot, and job environments may hold secrets), the
// pools and the cluster's membership files.
func (d *Daemon) stageRedacted() (string, error) {
	stage, err := os.MkdirTemp(d.Paths.Root, ".state-stage-*")
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	records := map[string][]byte{}
	for id, j := range d.jobs {
		c := *j
		if len(c.Request.Env) > 0 {
			env := make(map[string]string, len(c.Request.Env))
			for k := range c.Request.Env {
				env[k] = ""
			}
			c.Request.Env = env
		}
		data, err := json.MarshalIndent(&c, "", "  ")
		if err != nil {
			d.mu.Unlock()
			return stage, err
		}
		records[id] = data
	}
	d.mu.Unlock()
	for id, data := range records {
		if err := store.WriteFileAtomic(filepath.Join(stage, "jobs", id, "job.json"), data); err != nil {
			return stage, err
		}
	}
	copies := []string{"pools.json"}
	for _, f := range stateCluster {
		copies = append(copies, filepath.Join("cluster", f))
	}
	for _, name := range copies {
		data, err := os.ReadFile(filepath.Join(d.Paths.Root, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return stage, err
		}
		if err := store.WriteFileAtomic(filepath.Join(stage, name), data); err != nil {
			return stage, err
		}
	}
	return stage, store.WriteFileAtomic(filepath.Join(stage, filepath.FromSlash(redactedMarker)), nil)
}

// StartMove hands the coordinator role to a node: no new starts or submits from now on, and a full state
// snapshot for the target, which it gets with its next sync.
func (d *Daemon) StartMove(r MoveRequest, listenPort string) error {
	d.mu.Lock()
	n := d.nodes[r.Node]
	switch {
	case d.move != nil:
		d.mu.Unlock()
		return fmt.Errorf("%w: already moving to %s", ErrBadRequest, d.move.target)
	case r.Node == d.NodeID:
		d.mu.Unlock()
		return fmt.Errorf("%w: %s is this coordinator", ErrBadRequest, r.Node)
	case n == nil || n.lost:
		d.mu.Unlock()
		return fmt.Errorf("%w: node %s is not reporting (daleq nodes)", ErrBadRequest, r.Node)
	case n.info.Home == "" || n.info.Home == d.homeID:
		d.mu.Unlock()
		return fmt.Errorf("%w: node %s shares this home; move to a node on another machine", ErrBadRequest, r.Node)
	}
	adv := r.Advertise
	if adv == "" {
		host := n.info.Hostname
		if a := d.peerAddrs[r.Node]; a != "" {
			host = a
		}
		adv = net.JoinHostPort(host, listenPort)
	}
	d.move = &moveState{target: r.Node, advertise: adv}
	d.Logf("handing the coordinator role to %s (%s): no new starts", r.Node, adv)
	d.mu.Unlock()

	sha, err := d.buildState(true)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.move = nil
		return fmt.Errorf("state snapshot: %w", err)
	}
	d.move.blob = sha
	d.notifyLocked()
	return nil
}

// blobFetched notes that someone fetched a blob; when it is the move's state, the move is done.
func (d *Daemon) blobFetched(sha string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.move == nil || d.move.done || d.move.blob != sha {
		return
	}
	d.move.done = true
	d.Logf("%s took over as coordinator (%s); redirecting nodes, then becoming a node", d.move.target, d.move.advertise)
	// The full state holds the CA key: it has reached the target and goes now.
	if err := os.Remove(blob.In(d.Paths.Root).Path(sha)); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.Logf("remove the move's state blob: %v", err)
	}
	go func() {
		// Give the other nodes a few syncs to hear the redirect before this daemon turns into a node.
		time.Sleep(max(10*time.Second, 3*time.Duration(d.Config.PollMillis)*time.Millisecond))
		close(d.demote)
	}()
}

// Demoted is closed once this daemon handed its role on: its owner restarts it as a node of the new coordinator.
func (d *Daemon) Demoted() <-chan struct{} { return d.demote }

// MovedTo is the new coordinator's address, once the role moved.
func (d *Daemon) MovedTo() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.move == nil || !d.move.done {
		return ""
	}
	return d.move.advertise
}

// moving reports a move in progress (for refusing submits).
func (d *Daemon) movingLocked() string {
	if d.move == nil {
		return ""
	}
	return d.move.target
}

// adoptLocked takes the jobs a node says it runs: a coordinator that just took over knows them from the state as
// running (nothing to do) or as queued (its start order went out before the snapshot); one rebuilt from an older
// snapshot may not know them at all. It returns the jobs the node must stop: ones this coordinator already ended
// (cancelled, run again elsewhere, orphaned with a slot or lock it no longer holds) or placed on another node. A
// job orphaned only because its node was lost, and that nothing touched since, goes back to running (readoptLocked).
// Nothing may run on a node that the coordinator does not count: it would hold no budget or lock and could run twice.
func (d *Daemon) adoptLocked(node string, running []RunningJob, now time.Time) (stop []string) {
	for _, r := range running {
		if !model.ValidID(r.ID) {
			// The id names a directory here: only the form daleq gives ids is taken from a node.
			d.Logf("node %s reported a job with a malformed id %q: ignored", node, r.ID)
			continue
		}
		j := d.jobs[r.ID]
		switch {
		case j == nil:
			d.seq++
			t := r.StartedAt.UTC()
			j = &model.Job{Schema: model.SchemaVersion, ID: r.ID, Seq: d.seq, Key: "-",
				Request: model.Request{Cmd: r.Cmd, Cwd: r.Cwd, Kind: model.CPU, Weight: 1, Prepared: true},
				State:   model.Running, SubmittedAt: t, StartedAt: &t, Node: node}
			j.AddEvent(now, "adopted from node %s (not in this coordinator's records)", node)
			d.jobs[j.ID] = j
			_ = os.MkdirAll(d.Paths.JobDir(j.ID), 0o700)
		case j.State == model.Queued:
			t := r.StartedAt.UTC()
			j.State, j.StartedAt, j.Node = model.Running, &t, node
			j.AddEvent(now, "adopted from node %s", node)
		case d.readoptLocked(j, node):
			was := ""
			if j.FinishedAt != nil {
				was = " at " + j.FinishedAt.Local().Format("15:04:05")
			}
			j.State, j.FinishedAt, j.ExitCode, j.KillReason, j.LeaseLapsed, j.Notify = model.Running, nil, nil, "", false, nil
			if j.ReadyAt != nil {
				j.State = model.Ready
			}
			j.AddEvent(now, "node %s is back and still runs it: running again (it was orphaned%s)", node, was)
			d.Logf("node %s still runs job %s, orphaned when the node was lost: it counts as running again", node, r.ID)
		case j.Node != node || j.State.Terminal():
			if !d.stopSent[r.ID] {
				d.stopSent[r.ID] = true
				j.AddEvent(now, "node %s still ran it after this coordinator ended it (%s): told to stop it", node, j.State)
				d.saveLocked(j)
				d.Logf("node %s still runs job %s, which ended here as %s: stopping it there", node, r.ID, j.State)
			}
			stop = append(stop, r.ID)
			continue
		default:
			continue
		}
		d.saveLocked(j)
		d.notifyLocked()
	}
	return stop
}

// notePeer records where a node's calls come from.
func (d *Daemon) notePeer(node, remoteAddr string) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil || host == "" {
		return
	}
	d.mu.Lock()
	d.peerAddrs[node] = host
	d.mu.Unlock()
}

// peersLocked lists every member's address with the cluster port, for nodes to look for a new coordinator.
func (d *Daemon) peersLocked() []string {
	if d.ClusterPort == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(host string) {
		// A link-local address means something only on the link and interface it was seen on (fe80::…%en0).
		ip := net.ParseIP(strings.SplitN(host, "%", 2)[0])
		if host == "" || seen[host] || strings.Contains(host, "%") || (ip != nil && (ip.IsLinkLocalUnicast() || ip.IsLoopback())) {
			return
		}
		seen[host] = true
		out = append(out, net.JoinHostPort(host, d.ClusterPort))
	}
	for id, n := range d.nodes {
		add(d.peerAddrs[id])
		add(n.info.Hostname)
	}
	sort.Strings(out)
	// The address everyone joined with comes first: a node that lost the coordinator tries it before other names.
	if host, _, err := net.SplitHostPort(d.ClusterAddr); err == nil && host != "" {
		first := net.JoinHostPort(host, d.ClusterPort)
		list := []string{first}
		for _, p := range out {
			if p != first {
				list = append(list, p)
			}
		}
		out = list
	}
	return out
}

// refreshStateLocked rebuilds the state snapshot nodes keep, at most every StateEvery.
func (d *Daemon) refreshState() {
	d.mu.Lock()
	due := d.ClusterPort != "" && d.move == nil && time.Since(d.stateAt) > time.Duration(d.Config.StateEverySec)*time.Second
	if due {
		d.stateAt = time.Now()
	}
	d.mu.Unlock()
	if !due {
		return
	}
	sha, err := d.buildState(false)
	if err != nil {
		d.Logf("state snapshot: %v", err)
		return
	}
	d.mu.Lock()
	d.stateBlob = sha
	d.mu.Unlock()
}

// StateEvery is how often a coordinator in a cluster refreshes the state snapshot its nodes keep.
var StateEvery = 5 * time.Minute

// TakeOver turns this home into a coordinator from a state snapshot (the stream of a state blob): job records,
// pools, the cluster CA and membership. Files of jobs that run in this home (their spec.json is here) keep their
// own output; only their records come from the snapshot. A periodic snapshot keeps job environments by name only,
// so queued jobs that had environment variables fail with that reason rather than run without their values.
func TakeOver(p store.Paths, state *os.File) error {
	local := func(name string) bool { // jobs/<id>/... of a job this home runs
		parts := strings.SplitN(name, "/", 3)
		if len(parts) < 3 || parts[0] != "jobs" {
			return false
		}
		_, err := os.Stat(p.Spec(parts[1]))
		return err == nil
	}
	redacted := false
	var records []string
	_, err := pack.UnpackFilter(state, p.Root, func(name string) bool {
		switch {
		case name == redactedMarker:
			redacted = true
			return false
		case strings.HasPrefix(name, "jobs/") && strings.HasSuffix(name, "/job.json"):
			if !model.ValidID(strings.TrimSuffix(strings.TrimPrefix(name, "jobs/"), "/job.json")) {
				return false
			}
			records = append(records, name)
			return true
		case name == "pools.json":
			return true
		case strings.HasPrefix(name, "cluster/"):
			base := strings.TrimPrefix(name, "cluster/")
			return base == "ca.key" || slices.Contains(stateCluster, base)
		case strings.HasPrefix(name, "jobs/"):
			return !local(name)
		}
		return false
	})
	if err != nil || !redacted {
		return err
	}
	now := time.Now().UTC()
	for _, name := range records {
		path := filepath.Join(p.Root, filepath.FromSlash(name))
		var j model.Job
		if store.ReadJSON(path, &j) != nil || j.State != model.Queued || len(j.Request.Env) == 0 {
			continue
		}
		j.State, j.FinishedAt = model.Failed, &now
		j.KillReason = "its environment values are not kept in the state snapshot nodes hold; submit it again"
		j.AddEvent(now, "failed on takeover: %s", j.KillReason)
		if err := store.WriteJSON(path, &j); err != nil {
			return err
		}
	}
	return nil
}

// rekeyPools fixes pool keys after the coordinator role moved: a pool is keyed by its bare name on the
// coordinator's own node and name@node elsewhere, so the same pool has another key under a new coordinator.
// Slot references in active jobs follow.
func (d *Daemon) rekeyPools(saved map[string]*Pool) map[string]*Pool {
	out := map[string]*Pool{}
	remap := map[string]string{}
	for key, p := range saved {
		name, node := p.Name, p.Node
		if name == "" {
			name, node, _ = strings.Cut(key, "@")
		}
		if node == "" {
			node = d.NodeID
		}
		p.Name, p.Node = name, node
		nk := d.poolKey(node, name)
		out[nk] = p
		if nk != key {
			remap[key] = nk
		}
	}
	if len(remap) == 0 {
		return out
	}
	for _, j := range d.jobs {
		if !j.State.Active() {
			continue
		}
		changed := false
		for i, sl := range j.Slots {
			if nk, ok := remap[sl.Pool]; ok {
				j.Slots[i].Pool, changed = nk, true
			}
		}
		if h := j.Request.HealSlot; h != nil {
			if nk, ok := remap[h.Pool]; ok {
				h.Pool, changed = nk, true
			}
		}
		if changed {
			d.saveLocked(j)
		}
	}
	return out
}
