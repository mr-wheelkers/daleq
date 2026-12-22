package server

// Placement (PLAN phase 4, step 2). Every pass walks the queue in priority order and, for each job, looks at
// every node twice:
//
//   - could it ever run there? (static: OS, arch, tags, pinned node, the machine its files are on, capabilities,
//     memory, pool sizes). When no known node could, the job fails at once with the reason: impossible in this
//     cluster, or something to install on a named node. When a node has not finished detecting its
//     capabilities yet, or no node has joined, the job waits.
//   - can it run there now? (dynamic: CPU budget, IO slots, memory, node- and cluster-scope locks, free pool slots).
//
// Among the nodes where it can run now it goes to the least loaded. Budgets, IO slots, memory, pools and
// node-scope locks are per node; cluster-scope locks are cluster-wide. A job that has waited StarvationMin
// reserves what it is missing on the nodes it could use, so smaller jobs stop back-filling around it.

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/capability"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// nodeLoad is a node as one scheduling pass sees it.
type nodeLoad struct {
	id          string
	info        NodeInfo
	live        bool
	lastSync    time.Time // when it last synced (zero for the coordinator's own node)
	cpu, io     int
	mem         int // MiB set aside for the jobs running there
	jobs        int // jobs running there
	started     int // MiB set aside for jobs that just started: not yet in the node's own count of free memory
	cpuReserved bool
	reservedFor string // the job the node's CPU is held for
	memFor      string // the job the node's memory is held for: nothing else starts there
}

func (n *nodeLoad) budget(def int) int {
	if n.info.CPUBudget > 0 {
		return n.info.CPUBudget
	}
	return def
}

func (n *nodeLoad) ioSlots(def int) int {
	if n.info.IOSlots > 0 {
		return n.info.IOSlots
	}
	return def
}

// nodesLocked lists the known nodes: the coordinator's own (unless it runs none) and every node that synced.
func (d *Daemon) nodesLocked() []*nodeLoad {
	var out []*nodeLoad
	seen := map[string]bool{}
	if !d.Config.NoLocalNode {
		info := d.LocalNodeInfo()
		if n := d.nodes[d.NodeID]; n != nil {
			info = n.info
		}
		info.Caps = d.withFresh(info.Caps)
		out = append(out, &nodeLoad{id: d.NodeID, info: info, live: true})
		seen[d.NodeID] = true
	}
	ids := make([]string, 0, len(d.nodes))
	for id := range d.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if seen[id] {
			continue
		}
		n := d.nodes[id]
		out = append(out, &nodeLoad{id: id, info: n.info, live: !n.lost, lastSync: n.lastSync})
	}
	return out
}

// lockKey is where a lock lives: per node, or cluster-wide.
func lockKey(node string, l model.Lock) string {
	if l.Scope == model.ScopeCluster {
		return "cluster\x00" + l.Name
	}
	return node + "\x00" + l.Name
}

func locksFreeOn(node string, want []model.Lock, held map[string]*lockState, reserved map[string]bool) (free, blockedByReservation bool) {
	for _, l := range want {
		k := lockKey(node, l)
		if reserved[k] {
			return false, true
		}
		s := held[k]
		if s == nil {
			continue
		}
		if s.exclusive || (l.Mode != model.Shared && s.shared > 0) {
			return false, false
		}
	}
	return true, false
}

func takeLocksOn(node string, want []model.Lock, held map[string]*lockState) {
	for _, l := range want {
		k := lockKey(node, l)
		s := held[k]
		if s == nil {
			s = &lockState{}
			held[k] = s
		}
		if l.Mode == model.Shared {
			s.shared++
		} else {
			s.exclusive = true
		}
	}
}

// fitKind says why a node could never run a job.
type fitKind int

const (
	fits      fitKind = iota
	elsewhere         // pinned to another node: says nothing about the job
	filesAway         // could run there, but its files are on another machine
	unknown           // the node has not reported enough yet: wait
	install           // a capability, tag or pool is missing but could be added
	never             // the node can never run it
)

// staticFit says whether a node could ever run a request, and if not, why.
func (d *Daemon) staticFit(n *nodeLoad, r model.Request) (fitKind, string) {
	info := n.info
	if r.Node != "" && r.Node != n.id {
		return elsewhere, ""
	}
	movable := r.Snapshot != nil && !r.Here // its source can be checked out anywhere
	away := !movable && r.HealSlot == nil && !sameMachine(info, r.OriginHost, r.OriginOS)
	if r.OS != "" && info.OS != "" && info.OS != r.OS {
		return never, fmt.Sprintf("%s is %s, the job needs %s", n.id, info.OS, r.OS)
	}
	if fam := r.ShellFamily; fam != "" && r.Shell == "" && info.OS != "" && fam != defaultShellFamily(info.OS) {
		return never, fmt.Sprintf("%s would run it with %s, and the command is written for %s (add --shell or --os, or "+
			"write it for both)", n.id, defaultShellName(info.OS), fam)
	}
	if r.Arch != "" && info.Arch != "" && info.Arch != r.Arch {
		return never, fmt.Sprintf("%s is %s, the job needs %s", n.id, info.Arch, r.Arch)
	}
	if r.MemoryMB > 0 && info.MemoryMB > 0 && r.MemoryMB > info.MemoryMB {
		return never, fmt.Sprintf("%s has %d MB of memory, the job needs %d", n.id, info.MemoryMB, r.MemoryMB)
	}
	for _, need := range r.Needs {
		nd, err := capability.ParseNeed(need)
		if err != nil {
			return never, err.Error()
		}
		if info.OS != "" && !capability.PossibleOn(nd.Name, info.OS) {
			return never, fmt.Sprintf("%s cannot exist on %s (%s)", nd.Name, info.OS, n.id)
		}
		// A submit that just detected this tool here need not wait for the full detection.
		fresh := n.id == d.NodeID && d.freshLocked(nd.Name)
		if !fresh && !info.CapsKnown && n.id == d.NodeID && !d.Config.NoLocalNode && len(info.Caps) == 0 {
			return unknown, n.id + " is still detecting its tools"
		}
		if !fresh && !info.CapsKnown {
			return unknown, n.id + " has not reported its tools yet"
		}
		if !nd.Satisfied(info.Caps) {
			have := ""
			if v, ok := info.Caps[nd.Name]; ok {
				have = fmt.Sprintf(" (it has %s %s)", nd.Name, v)
			}
			return install, fmt.Sprintf("install %s on %s%s", nd, n.id, have)
		}
	}
	if sn := r.Snapshot; sn != nil && !sn.Full && sn.Remote != "" && !r.Here && !sameMachine(info, r.OriginHost, r.OriginOS) {
		if ok, known := info.Access[capability.GitAccessKey(sn.Remote)]; known && !ok {
			return install, fmt.Sprintf("%s could not fetch %s last time (if it has no access to the remote, give it; it tries again %s after the failure)", n.id, sn.Remote, fetchRetryAfter)
		}
	}
	for _, t := range r.Tags {
		if !contains(info.Tags, t) {
			return install, fmt.Sprintf("tag %s on %s (\"tags\" in its config.json)", t, n.id)
		}
	}
	for name, count := range r.Resources {
		key := d.poolKey(n.id, name)
		if d.pools[key] == nil {
			return install, fmt.Sprintf("%s has no %s pool", n.id, name)
		}
		if usable := d.usableLocked(key); count > usable {
			return never, fmt.Sprintf("needs %d %s slot(s), %s has %d usable (daleq doctor; daleq pools reset)", count, name, n.id, usable)
		}
	}
	if away {
		hint := "it is not in a git repository with a commit"
		if r.Here {
			hint = "it was submitted with --here"
		}
		return filesAway, fmt.Sprintf("%s could run it, but its files are on %s and %s", n.id, r.OriginHost, hint)
	}
	return fits, ""
}

// sameMachine reports whether a node is where a request's files are: same host and same OS (WSL and the Windows
// it runs on share a hostname, not a filesystem view). Unknown means yes.
func sameMachine(info NodeInfo, host, goos string) bool {
	if host == "" || info.Hostname == "" {
		return true // not known: real nodes always report a hostname
	}
	return sameHost(info.Hostname, host) && (goos == "" || info.OS == "" || info.OS == goos)
}

func sameHost(a, b string) bool {
	short := func(h string) string {
		h = strings.ToLower(h)
		if i := strings.IndexByte(h, '.'); i > 0 {
			h = h[:i]
		}
		return h
	}
	return short(a) == short(b)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// unfit explains why no node could run a request, and whether it should wait instead of failing.
func (d *Daemon) unfit(nodes []*nodeLoad, r model.Request) (reason string, wait bool) {
	var installs, nevers, unknowns, aways []string
	for _, n := range nodes {
		switch k, why := d.staticFit(n, r); k {
		case filesAway:
			aways = append(aways, why)
		case unknown:
			unknowns = append(unknowns, why)
		case install:
			installs = append(installs, why)
		case never:
			nevers = append(nevers, why)
		}
	}
	switch {
	case len(nodes) == 0:
		return "waiting for a node to join", true
	case len(unknowns) > 0:
		return unknowns[0], true
	case len(installs) > 0:
		return "needs an install: " + strings.Join(append(installs, aways...), "; "), false
	case len(aways) > 0:
		return "cannot run where its files are: " + strings.Join(append(nevers, aways...), "; "), false
	case len(nevers) > 0:
		return "impossible in this cluster: " + strings.Join(nevers, "; "), false
	case r.Node != "":
		return "no node " + r.Node + " has joined", true
	}
	return "waiting for the machine its files are on (" + r.OriginHost + ") to run a node", true
}

// notReporting says why a job waits for a node whose lease lapsed. A node whose daemon cannot reach the coordinator
// looks the same from here as one that is off: both are named, since the node's own machine may well still reach the
// coordinator (a submit from there got through), which tells its user nothing about the daemon. A job pinned there
// (--here, --node, files only there) waits until the node syncs again: the node learns of jobs only through syncs.
func notReporting(n *nodeLoad, r model.Request, now time.Time) string {
	why := n.id + " is not reporting"
	if !n.lastSync.IsZero() {
		since := n.lastSync.Local().Format("15:04")
		if now.Sub(n.lastSync) >= 20*time.Hour {
			since = n.lastSync.Local().Format("Jan 2 15:04")
		}
		why += fmt.Sprintf(" (no sync since %s, %s ago)", since, now.Sub(n.lastSync).Round(time.Minute))
	}
	why += ": its daemon cannot reach the coordinator, or is not running (\"sync failed\" lines in daemon.log on " + n.id + " say which)"
	if r.Here || r.Node == n.id {
		why += "; the job is pinned there and starts once it syncs again"
	}
	return why
}

// usageByNode sums what running jobs hold per node, and the locks (keyed per scope).
func (d *Daemon) usageByNode(nodes []*nodeLoad) (map[string]*nodeLoad, map[string]*lockState) {
	byID := map[string]*nodeLoad{}
	for _, n := range nodes {
		byID[n.id] = n
	}
	locks := map[string]*lockState{}
	now := d.Now()
	for _, j := range d.jobs {
		if j.State != model.Running && j.State != model.Ready {
			continue
		}
		if n := byID[j.Node]; n != nil {
			if j.Request.Kind == model.IO {
				n.io++
			} else {
				n.cpu += j.Request.Weight
			}
			n.mem += memoryHeld(j)
			n.jobs++
			// A job that just started has not taken its memory yet: the node still counts that as free.
			if j.StartedAt != nil && now.Sub(*j.StartedAt) < memorySettle {
				n.started += max(0, memoryHeld(j)-j.PeakMemoryMB)
			}
		}
		takeLocksOn(j.Node, j.Request.Locks, locks)
	}
	return byID, locks
}

// scheduleLocked starts every queued job that fits somewhere, highest effective priority first.
func (d *Daemon) scheduleLocked() {
	d.warmPoolsLocked()
	now := d.Now()
	nodes := d.nodesLocked()
	_, held := d.usageByNode(nodes)
	reservedLocks := map[string]bool{} // wanted by a starving job: no new holders
	reservedPools := map[string]bool{}
	starving := func(j *model.Job) bool {
		return now.Sub(j.SubmittedAt) >= time.Duration(d.Config.StarvationMin)*time.Minute
	}
	known := d.memoryKnownLocked()
	type need struct {
		mb   int
		from string
	}
	needs := map[string]need{} // node → what the job being placed needs there
	waiting := map[string]string{}
	if t := d.movingLocked(); t != "" { // handing the role on: nothing new starts here
		for _, j := range d.queueLocked(now) {
			waiting[j.ID] = "the coordinator is moving to " + t
		}
		d.waiting = waiting
		return
	}
	for _, j := range d.queueLocked(now) {
		r := j.Request
		if r.NotBefore != nil && now.Before(*r.NotBefore) {
			waiting[j.ID] = "retry not before " + r.NotBefore.Local().Format("15:04:05")
			continue
		}
		if why, cancel := d.depsLocked(j); why != "" {
			if cancel {
				d.finishLocked(j, now, model.Cancelled, nil, why)
			} else {
				waiting[j.ID] = why
			}
			continue
		}
		var candidates []*nodeLoad
		for _, n := range nodes {
			if k, _ := d.staticFit(n, r); k == fits {
				candidates = append(candidates, n)
			}
		}
		if len(candidates) == 0 {
			reason, wait := d.unfit(nodes, r)
			if !wait {
				d.finishLocked(j, now, model.Failed, nil, "cannot run: "+reason)
				continue
			}
			waiting[j.ID] = reason
			continue
		}
		var best *nodeLoad
		bestScore := 0.0
		why := ""
		anyLive := false
		for _, n := range candidates {
			if !n.live {
				why = notReporting(n, r, time.Now())
				continue
			}
			anyLive = true
			w := min(max(r.Weight, 1), n.budget(d.Config.CPUBudget))
			if free, byRes := locksFreeOn(n.id, r.Locks, held, reservedLocks); !free {
				why = "waiting for a lock"
				if !byRes && starving(j) {
					for _, l := range r.Locks {
						reservedLocks[lockKey(n.id, l)] = true
					}
				} else if !byRes {
					// A writer waiting on readers takes no more readers in the meantime: otherwise a stream of shared
					// holders, each arriving before the last one ends, keeps it waiting until it starves.
					for _, l := range r.Locks {
						if s := held[lockKey(n.id, l)]; l.Mode != model.Shared && s != nil && s.shared > 0 && !s.exclusive {
							reservedLocks[lockKey(n.id, l)] = true
						}
					}
				}
				continue
			}
			if len(r.Resources) > 0 && !d.resourcesFreeLocked(r, n.id, reservedPools) {
				why = "waiting for " + poolNames(r.Resources) + " on " + n.id
				blocked := false
				for name := range r.Resources {
					blocked = blocked || reservedPools[d.poolKey(n.id, name)]
				}
				if !blocked && d.reclaimLeasesLocked(j, n.id, now) {
					for name := range r.Resources { // the reclaimed slots are healing for this job
						reservedPools[d.poolKey(n.id, name)] = true
					}
					continue
				}
				if starving(j) {
					for name := range r.Resources {
						reservedPools[d.poolKey(n.id, name)] = true
					}
				}
				continue
			}
			if n.memFor != "" {
				why = "memory held for " + n.memFor + ", which waited longer, on " + n.id
				continue
			}
			mb, from := memoryNeed(r, known, n, d.Config.CPUBudget)
			needs[n.id] = need{mb, from}
			if wait := d.memoryWait(n, r, mb, from); wait != "" {
				why = wait
				if starving(j) {
					n.memFor = j.ID // let the node drain for this one
				}
				continue
			}
			var score float64
			if r.Kind == model.IO {
				slots := n.ioSlots(d.Config.IOSlots)
				if n.io >= slots {
					why = fmt.Sprintf("io slots full on %s (%d)", n.id, slots)
					continue
				}
				score = float64(n.io+1) / float64(slots)
			} else {
				budget := n.budget(d.Config.CPUBudget)
				if n.cpuReserved {
					why = "cpu held for " + n.reservedFor + ", which waited longer, on " + n.id
					continue
				}
				if n.cpu+w > budget {
					why = fmt.Sprintf("cpu %d/%d on %s%s", n.cpu, budget, n.id, d.cpuHoldersLocked(n.id, now))
					if starving(j) {
						n.cpuReserved, n.reservedFor = true, j.ID // let it drain for this one
					}
					continue
				}
				score = float64(n.cpu+w) / float64(budget)
			}
			if best == nil || score < bestScore {
				best, bestScore = n, score
			}
		}
		if best == nil {
			if r.IfNodeUp && !anyLive {
				d.finishLocked(j, now, model.Failed, nil, "cannot run: "+why+" (submitted with --if-node-up)")
				continue
			}
			waiting[j.ID] = why
			continue
		}
		if r.Kind != model.IO {
			if w := min(max(r.Weight, 1), best.budget(d.Config.CPUBudget)); w != r.Weight {
				j.Request.Weight = w // capped to the node's budget
			}
		}
		if len(r.Resources) > 0 {
			d.leaseLocked(j, best.id)
		}
		if d.Config.Memory != "off" {
			j.MemoryHeldMB = needs[best.id].mb
		}
		d.startLocked(j, best.id, now)
		if r.Kind == model.IO {
			best.io++
		} else {
			best.cpu += j.Request.Weight
		}
		best.mem += memoryHeld(j)
		best.started += memoryHeld(j)
		best.jobs++
		takeLocksOn(best.id, r.Locks, held)
	}
	d.waiting = waiting
}

// cpuHoldersLocked says which jobs hold a node's CPU budget, for a job that waits for it: the heaviest first,
// each with its weight and how long it has run, so the wait can be judged ("taken by 94ef (8, 12m), …").
func (d *Daemon) cpuHoldersLocked(node string, now time.Time) string {
	var held []*model.Job
	for _, j := range d.jobs {
		if j.Node == node && (j.State == model.Running || j.State == model.Ready) && j.Request.Kind != model.IO {
			held = append(held, j)
		}
	}
	if len(held) == 0 {
		return ""
	}
	sort.Slice(held, func(a, b int) bool {
		if wa, wb := held[a].Request.Weight, held[b].Request.Weight; wa != wb {
			return wa > wb
		}
		return held[a].Seq < held[b].Seq
	})
	var parts []string
	for i, j := range held {
		if i == 3 {
			parts = append(parts, fmt.Sprintf("%d more", len(held)-3))
			break
		}
		p := fmt.Sprintf("%s (%d", j.ID[len(j.ID)-4:], max(j.Request.Weight, 1))
		if j.StartedAt != nil {
			p += ", " + now.Sub(*j.StartedAt).Round(time.Minute).String()
		}
		parts = append(parts, p+")")
	}
	return ": taken by " + strings.Join(parts, ", ")
}

func poolNames(res map[string]int) string {
	names := make([]string, 0, len(res))
	for k, n := range res {
		names = append(names, fmt.Sprintf("%d %s", n, k))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// placementCheckLocked refuses, at submit, a request no known node could ever run (and says why).
func (d *Daemon) placementCheckLocked(r model.Request) error {
	nodes := d.nodesLocked()
	for _, n := range nodes {
		if k, _ := d.staticFit(n, r); k == fits {
			return nil
		}
	}
	if reason, wait := d.unfit(nodes, r); !wait {
		return fmt.Errorf("cannot run: %s", reason)
	}
	return nil
}

// originOSLocked is the OS of the node a request was submitted from.
func (d *Daemon) originOSLocked(origin string) string {
	if origin == "" || origin == d.NodeID {
		return runtime.GOOS
	}
	if n := d.nodes[origin]; n != nil {
		return n.info.OS
	}
	return ""
}

// originHost is the hostname of the machine a request was submitted from.
func (d *Daemon) originHostLocked(origin string) string {
	if origin == "" || origin == d.NodeID {
		h, _ := os.Hostname()
		return h
	}
	if n := d.nodes[origin]; n != nil {
		return n.info.Hostname
	}
	return ""
}

// defaultShellFamily is the family of a node's default shell: cmd.exe on Windows, sh elsewhere.
func defaultShellFamily(goos string) string {
	if goos == "windows" {
		return "cmd"
	}
	return "sh"
}

func defaultShellName(goos string) string {
	if goos == "windows" {
		return "cmd.exe"
	}
	return "sh"
}
