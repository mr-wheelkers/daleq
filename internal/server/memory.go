package server

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// Memory. Nobody can say in advance how much memory a build or a test run takes, so the scheduler does not ask:
// supervisors measure each job's peak, and the next job of the same kind has that much set aside for it. Three
// rules keep a node from running out, each of them only ever holding a job back, never stopping one:
//
//   - the memory set aside for the jobs running on a node, plus this job's, stays under memoryShare of the node's;
//   - the node has this job's memory, and at least memoryMargin, free right now;
//   - a job that waited past the starvation limit gets the node to itself: nothing else starts there.
//
// A node with no job running always takes the next one: a job that needs more than the machine has would wait
// for ever otherwise, and running alone is the best it can get.

const (
	memoryShare      = 90 // percent of a node's memory that jobs may be planned into
	memoryRuns       = 3  // a kind of job is planned by the largest of its last runs
	memoryPerCPUUnit = 1024
	memoryPerIOJob   = 256
	// memorySettle is how long a started job's memory is taken off the node's free memory: until it has had time
	// to take it, and the node to report that.
	memorySettle = time.Minute
)

// memoryMargin is what stays free on a node of total MiB when a job starts beside others.
func memoryMargin(total int) int { return max(1024, total/10) }

var worktreeDir = regexp.MustCompile(`[/\\]\.claude[/\\]worktrees[/\\][^/\\]+`)

// memoryKey names a job's kind for memory: the same task (or, without one, the same command) of the same
// project. Worktrees of a project share its remote; without a remote, the folder stands for the project.
func memoryKey(r model.Request) string {
	project := ""
	if r.Snapshot != nil {
		project = r.Snapshot.Remote
	}
	if project == "" {
		project = worktreeDir.ReplaceAllString(r.Cwd, "")
	}
	what := "cmd:" + r.Cmd
	if r.Task != "" {
		what = "task:" + r.Task
	}
	if r.Plugin != "" {
		what = "plugin:" + r.Plugin
	}
	return strings.ToLower(project) + "\x00" + what
}

// onNode is the key of a kind of job's runs on one node.
func onNode(node, kind string) string { return node + "\x00\x00" + kind }

// memoryKnownLocked is what each kind of job took: the largest peak of its last memoryRuns finished runs, on each
// node (onNode) and on any (memoryKey). The same job takes another amount on another machine.
func (d *Daemon) memoryKnownLocked() map[string]int {
	type run struct{ seq, peak int }
	runs := map[string][]run{}
	for _, j := range d.jobs {
		if j.PeakMemoryMB > 0 && j.State.Terminal() {
			k := memoryKey(j.Request)
			for _, k := range []string{k, onNode(j.Node, k)} {
				runs[k] = append(runs[k], run{int(j.Seq), j.PeakMemoryMB})
			}
		}
	}
	known := map[string]int{}
	for k, rs := range runs {
		sort.Slice(rs, func(a, b int) bool { return rs[a].seq > rs[b].seq })
		for _, r := range rs[:min(len(rs), memoryRuns)] {
			known[k] = max(known[k], r.peak)
		}
	}
	return known
}

// memoryNeed is how much memory to set aside for a job on a node, and where the number comes from: what it asked
// for, what its kind took before (on this node, else on any other), or a guess from its share of the CPUs.
func memoryNeed(r model.Request, known map[string]int, n *nodeLoad, defBudget int) (mb int, from string) {
	if r.MemoryMB > 0 {
		return r.MemoryMB, "asked"
	}
	kind := memoryKey(r)
	if mb := known[onNode(n.id, kind)]; mb > 0 {
		return mb, "measured"
	}
	if mb := known[kind]; mb > 0 {
		return mb, "measured"
	}
	if r.Kind == model.IO {
		return memoryPerIOJob, "guessed"
	}
	per := memoryPerCPUUnit
	if total, budget := n.info.MemoryMB, n.budget(defBudget); total > 0 && budget > 0 {
		per = min(per, total*memoryShare/100/budget) // a machine with little memory per core is not throttled by a guess
	}
	return max(r.Weight, 1) * per, "guessed"
}

// memoryHeld is what a running job counts for: what was set aside, or more once it took more.
func memoryHeld(j *model.Job) int {
	return max(j.MemoryHeldMB, j.PeakMemoryMB, j.Request.MemoryMB)
}

// memoryWait says why a job that needs mb cannot start on n now, or "" when it can.
func (d *Daemon) memoryWait(n *nodeLoad, r model.Request, mb int, from string) string {
	total := n.info.MemoryMB
	if total <= 0 {
		return "" // a node that does not know its memory is not accounted
	}
	if d.Config.Memory == "off" {
		if r.MemoryMB > 0 && n.mem+r.MemoryMB > total {
			return fmt.Sprintf("waiting for memory on %s (%d of %d MB in use)", n.id, n.mem, total)
		}
		return ""
	}
	if n.jobs == 0 {
		return ""
	}
	limit := total * memoryShare / 100
	if from == "asked" {
		limit = total // what a job asks for is planned to the last megabyte, as before
	}
	what := map[string]string{"asked": "it asks for", "measured": "it took", "guessed": "it may take"}[from]
	if n.mem+mb > limit {
		return fmt.Sprintf("waiting for memory on %s (%d of %d MB in use; %s %d MB)", n.id, n.mem, total, what, mb)
	}
	if free := n.info.FreeMB - n.started; n.info.FreeMB > 0 {
		want := memoryMargin(total)
		if from != "guessed" {
			want = max(want, mb)
		}
		if free < want {
			return fmt.Sprintf("waiting for memory on %s (%d MB free; %s %d MB)", n.id, max(free, 0), what, mb)
		}
	}
	return ""
}
