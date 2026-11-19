package hook

// The verify gate: a Claude Code Stop hook that keeps an agent from stopping while the project's own tasks fail.
//
// A project opts in with `[verify] tasks = ["test", "lint"]` in .daleq.toml, naming tasks it defines. On Stop the
// hook submits them through daleq like `daleq run NAME` does, so an unchanged tree reuses the earlier result and a
// repeated Stop costs nothing. A task's reuse_on holds here as in `daleq run`: an edit to a file outside its globs
// changes nothing for the hook either. A task that did not pass blocks the stop with a short reason for the agent.
//
// What it never does:
//   - loop: it does not block twice on the same failed jobs (stop_hook_active), and after StopBlocks blocks in a
//     row it lets the stop through. Whenever it lets a failure through, the user is told.
//   - outlast its timeout: when a task is still running after the wait, the stop goes through and the user gets
//     the job id. The next Stop finds the job's result.
//   - start a command nobody chose to run: it only reruns a task that was already run on purpose (the same
//     command, directory and environment, by `daleq run` or daleq_submit), so a committed .daleq.toml gains nothing
//     by naming a task here. A task never run blocks once, asking the agent to run it.
//   - hold anyone on its own trouble: no opt-in, a broken .daleq.toml, an unreachable daemon or a refused submit
//     all let the stop through.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/fingerprint"
	"github.com/mr-wheelkers/daleq/internal/mcp"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/project"
	daemon "github.com/mr-wheelkers/daleq/internal/server" // hook.go has a const named server
	"github.com/mr-wheelkers/daleq/internal/store"
)

const (
	// StopTimeout is the timeout, in seconds, the Stop hook is registered with (hooks/hooks.json, daleq init).
	StopTimeout = 300
	// StopWait is how long the hook waits for the tasks. The rest of StopTimeout is room for git, the submits and a
	// daemon that has to start. DALEQ_VERIFY_WAIT (seconds) changes it, for a hook registered with another timeout.
	StopWait = 240 * time.Second
	// StopBlocks is how many times in a row the hook blocks before it lets the stop through.
	StopBlocks = 3

	failureLines = 5   // of output shown per failed task
	lineWidth    = 200 // longer lines are cut
	stateDays    = 14  // a session's state is dropped after this long
)

type stopInput struct {
	SessionID   string `json:"session_id"`
	Cwd         string `json:"cwd"`
	Active      bool   `json:"stop_hook_active"` // Claude Code is already continuing because a Stop hook blocked
	Mode        string `json:"permission_mode"`
	LastMessage string `json:"last_assistant_message"`
}

// stopOutput is what Claude Code reads on stdout: decision "block" with a reason for the agent, and systemMessage,
// which it shows to the user.
type stopOutput struct {
	Decision      string `json:"decision,omitempty"`
	Reason        string `json:"reason,omitempty"`
	SystemMessage string `json:"systemMessage,omitempty"`
}

// stopState is what the hook remembers between the Stops of one session in one checkout.
type stopState struct {
	Blocks     int               `json:"blocks,omitempty"`     // blocks in a row
	Last       map[string]string `json:"last,omitempty"`       // the last block: task → failed job id ("" = never run)
	Impossible map[string]string `json:"impossible,omitempty"` // tasks the agent declared impossible → its reason
}

// impossibleRe is the agent's way out: a line of its last message, `daleq-verify: impossible TASK: REASON`.
var impossibleRe = regexp.MustCompile("(?m)^[\\s>*_`-]*daleq-verify: impossible ([A-Za-z0-9_-]+): *(\\S.*?)[\\s*_`]*$")

type outcome int

const (
	passed     outcome = iota
	failed             // finished, and not as a success
	unrun              // never run on purpose: the hook does not start it
	running            // still queued or running when the wait ran out
	impossible         // declared impossible by the agent
	skipped            // could not be checked (a refused submit, a lost daemon)
)

type verdict struct {
	task   string
	out    outcome
	cmd    string
	job    model.View
	reused bool   // failed: the earlier failed run stands, the tree has not changed since
	stale  bool   // submit joined a run that started before the latest changes
	why    string // skipped: the error; impossible: the agent's reason
}

// Stop reads the Stop hook input and writes the decision to stdout. It always exits 0: a block is JSON.
// DALEQ_HOOK=off disables it.
func Stop(in io.Reader, stdout io.Writer, cl client.Client) int {
	wait := StopWait
	if n, err := strconv.Atoi(os.Getenv("DALEQ_VERIFY_WAIT")); err == nil && n > 0 {
		wait = time.Duration(n) * time.Second
	}
	return stop(in, stdout, cl, wait, StopBlocks)
}

func stop(in io.Reader, stdout io.Writer, cl client.Client, wait time.Duration, maxBlocks int) int {
	if os.Getenv("DALEQ_HOOK") == "off" {
		return 0
	}
	deadline := time.Now().Add(wait)
	var h stopInput
	br := bufio.NewReader(in)
	if b, err := br.Peek(3); err == nil && string(b) == "\xef\xbb\xbf" { // see PreToolUse
		br.Discard(3)
	}
	if err := json.NewDecoder(br).Decode(&h); err != nil {
		return 0
	}
	if h.Mode == "plan" {
		return 0 // in plan mode the agent changes nothing, so there is nothing new to check and nothing it could fix
	}
	if h.Cwd == "" {
		h.Cwd, _ = os.Getwd()
	}
	root, tasks, err := project.Verify(h.Cwd)
	if err != nil {
		say(stdout, stopOutput{SystemMessage: "daleq verify: not checked, the project's settings are broken: " + err.Error()})
		return 0
	}
	if len(tasks) == 0 {
		return 0
	}
	statePath := stopStatePath(cl.Paths, h.SessionID, root)
	var st stopState
	_ = store.ReadJSON(statePath, &st)
	// The way out counts only for a task the agent was just blocked on: it has seen the failure it gives up on.
	for _, m := range impossibleRe.FindAllStringSubmatch(h.LastMessage, -1) {
		if _, blocked := st.Last[m[1]]; blocked {
			if st.Impossible == nil {
				st.Impossible = map[string]string{}
			}
			st.Impossible[m[1]] = clip(m[2])
		}
	}

	prior, err := cl.Call(daemon.Request{Op: daemon.OpList, All: true})
	if err != nil {
		say(stdout, stopOutput{SystemMessage: "daleq verify: not checked, daleq is not reachable: " + clip(err.Error())})
		return 0
	}
	vs := make([]verdict, len(tasks))
	reqs := make([]*model.Request, len(tasks))
	for i, name := range tasks {
		v := &vs[i]
		v.task = name
		if why, ok := st.Impossible[name]; ok {
			v.out, v.why = impossible, why
			continue
		}
		r := model.Request{Task: name, Cwd: h.Cwd, Session: h.SessionID}
		if _, err := project.Apply(&r); err != nil {
			v.out, v.why = skipped, err.Error()
			continue
		}
		if r.Shell == "" && r.OS == "" && r.Node == "" {
			r.ShellFamily = proc.SyntaxFamily(r.Cmd) // as daleq run does: see model.Request.ShellFamily
		}
		v.cmd = r.Cmd
		prev := lastRun(prior.Jobs, r)
		if prev == nil {
			v.out = unrun
			continue
		}
		// A failure is not run again while the tree is as it was: the result would be the same, and daleq run
		// reruns it for whoever thinks otherwise (a flaky test, a fix outside the tree). The tree is what a submit
		// of r would be keyed on: with reuse_on in the task, the files matching its globs.
		if (prev.State == model.Failed || prev.State == model.TimedOut || prev.State == model.IdleKilled) &&
			prev.Fingerprint != "" && prev.Fingerprint == sourceOf(r) {
			if res, err := cl.Call(daemon.Request{Op: daemon.OpStatus, Ref: prev.ID}); err == nil && res.Job != nil {
				v.out, v.job, v.reused = failed, *res.Job, true
				continue
			}
		}
		// Through client.Call, like every submit: the user's Claude Code deny rules hold here too.
		res, err := cl.Call(daemon.Request{Op: daemon.OpSubmit, Job: &r})
		if err != nil {
			v.out, v.why = skipped, err.Error()
			continue
		}
		v.out, v.job, v.stale, reqs[i] = running, *res.Job, res.Job.SourceChanged, &r
	}
	left := func() time.Duration { return max(time.Until(deadline), time.Millisecond) } // 0 would wait without limit
	for i := range vs {
		v := &vs[i]
		for v.out == running {
			job, err := cl.WaitFor(v.job.ID, left(), false, nil)
			if err != nil {
				v.out, v.why = skipped, err.Error()
				break
			}
			v.job = job
			switch {
			case !job.State.Terminal():
				// Out of time. The job runs on; its result is there for the next Stop.
			case v.stale:
				// That run started before the latest changes and says nothing about them: run the task on this tree.
				v.stale = false
				if res, err := cl.Call(daemon.Request{Op: daemon.OpSubmit, Job: reqs[i]}); err != nil {
					v.out, v.why = skipped, err.Error()
				} else {
					v.job = *res.Job
					continue
				}
			case job.State == model.Succeeded:
				v.out = passed
			default:
				v.out = failed
			}
			break
		}
	}

	var open []verdict // what stands between the agent and stopping
	marks := map[string]string{}
	for _, v := range vs {
		switch v.out {
		case failed:
			open = append(open, v)
			marks[v.task] = v.job.ID
		case unrun:
			open = append(open, v)
			marks[v.task] = ""
		}
	}
	notes := userNotes(vs, wait)
	letThrough := func(lines []string) int {
		st.Blocks, st.Last = 0, nil
		_ = saveStopState(statePath, st)
		if len(lines) > 0 {
			say(stdout, stopOutput{SystemMessage: strings.Join(lines, "\n")})
		}
		return 0
	}
	if len(open) == 0 {
		return letThrough(notes)
	}
	why := ""
	switch {
	case h.Active && sameMarks(st.Last, marks):
		why = "the agent stopped again without changing anything"
	case st.Blocks >= maxBlocks:
		why = fmt.Sprintf("it was held back %d times in a row", st.Blocks)
	}
	if why == "" {
		st.Blocks++
		st.Last = marks
		if err := saveStopState(statePath, st); err != nil {
			// Without the count nothing bounds the blocks, so there is none.
			why = "daleq cannot keep count of its blocks (" + clip(err.Error()) + ")"
		}
	}
	if why != "" {
		lines := []string{"daleq verify: NOT verified. The stop went through because " + why + "."}
		for _, v := range open {
			lines = append(lines, "- "+headline(v))
		}
		return letThrough(append(lines, notes...))
	}
	say(stdout, stopOutput{Decision: "block", Reason: blockReason(cl, vs, len(open)), SystemMessage: strings.Join(notes, "\n")})
	return 0
}

// sourceOf is the source fingerprint a submit of r gets (client.prepareHere, Daemon.Submit).
func sourceOf(r model.Request) string {
	fp, _ := fingerprint.Scoped(r.Cwd, r.Cmd, r.Outputs, r.ReuseOn)
	return fp
}

// lastRun is the newest job that ran r's command in r's directory with r's environment, or nil. That one exists
// means someone chose to run exactly this before, under Claude Code's permission rules or by hand.
func lastRun(jobs []model.View, r model.Request) *model.View {
	var last *model.View
	for i := range jobs {
		j := &jobs[i]
		if j.Request.Cmd != r.Cmd || j.Request.Cwd != r.Cwd || len(j.Request.Env) != len(r.Env) {
			continue
		}
		same := true
		for k, v := range r.Env {
			if got, ok := j.Request.Env[k]; !ok || got != v {
				same = false
			}
		}
		if same && (last == nil || j.Seq > last.Seq) {
			last = j
		}
	}
	return last
}

// sameMarks reports whether everything open now was open, with the same failed jobs, at the last block: nothing
// changed in between, so blocking again would ask for the same thing again.
func sameMarks(last, now map[string]string) bool {
	if len(last) == 0 {
		return false
	}
	for task, id := range now {
		if was, ok := last[task]; !ok || was != id {
			return false
		}
	}
	return true
}

// headline is the outcome of a task that stands in the way, on one line.
func headline(v verdict) string {
	switch v.out {
	case unrun:
		return v.task + ": never run here"
	case running:
		return fmt.Sprintf("%s: still %s, job %s (daleq wait %s)", v.task, v.job.State, v.job.ID, v.job.ID)
	}
	s := fmt.Sprintf("%s: %s", v.task, strings.ReplaceAll(string(v.job.State), "_", " "))
	if v.job.ExitCode != nil && v.job.State == model.Failed {
		s += fmt.Sprintf(" (exit %d)", *v.job.ExitCode)
	}
	s += ", job " + v.job.ID
	if v.reused {
		if g := v.job.Request.ReuseOn; len(g) > 0 && v.job.Request.ReuseFallback == "" {
			s += " (not run again: no file matching its reuse_on, " + strings.Join(g, ", ") + ", has changed since)"
		} else {
			s += " (not run again: the tree has not changed since)"
		}
	}
	return s
}

// userNotes are the lines the user is shown whatever the decision: what was not verified, and why.
func userNotes(vs []verdict, wait time.Duration) []string {
	var notes []string
	for _, v := range vs {
		switch v.out {
		case running:
			notes = append(notes, fmt.Sprintf("daleq verify: %s was still %s after %s (job %s), so this stop was not "+
				"verified. `daleq wait %s` shows how it ends; the next stop checks it.",
				v.task, v.job.State, wait.Round(time.Second), v.job.ID, v.job.ID))
		case impossible:
			notes = append(notes, fmt.Sprintf("daleq verify: %s was NOT verified: the agent declared it impossible (%s).", v.task, v.why))
		case skipped:
			notes = append(notes, fmt.Sprintf("daleq verify: %s was not checked: %s", v.task, clip(v.why)))
		}
	}
	return notes
}

// blockReason is what the agent reads when it may not stop yet: per open task its job id, the first failure
// lines and where the full log is.
func blockReason(cl client.Client, vs []verdict, open int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "daleq verify: not done yet, %d of this project's %d verify task(s) did not pass.\n", open, len(vs))
	neverRun := false
	for _, v := range vs {
		switch v.out {
		case failed:
			fmt.Fprintf(&b, "- %s\n", headline(v))
			for _, l := range mcp.FailureLines(cl, v.job, failureLines) {
				fmt.Fprintf(&b, "    %s\n", clip(l))
			}
			fmt.Fprintf(&b, "    full log: daleq logs %s (or daleq_logs; --grep RE finds more)\n", v.job.ID)
		case unrun:
			neverRun = true
			fmt.Fprintf(&b, "- %s. Run it yourself once: daleq run %s (or daleq_submit {\"task\": %q}). It runs: %s\n",
				headline(v), v.task, v.task, clip(v.cmd))
		case running:
			fmt.Fprintf(&b, "- %s\n", headline(v))
		}
	}
	if neverRun {
		b.WriteString("The hook starts no command that nobody ran before; after one run on purpose it reruns the task itself.\n")
	}
	b.WriteString("Fix what failed and finish again (`daleq run TASK` runs one again). If a task cannot pass for a " +
		"reason outside your work (a missing tool or secret, a failure that was there before), do not work around " +
		"it: tell the user why and end your reply with the line\n" +
		"daleq-verify: impossible TASK: REASON\n" +
		"The user is shown it, and the task is left out for the rest of the session.")
	return b.String()
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > lineWidth {
		return string(r[:lineWidth]) + "…"
	}
	return s
}

// say writes the hook's answer. No HTML escaping: commands and output are full of &&, < and >.
func say(w io.Writer, out stopOutput) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
}

// stopStatePath is where a session's state for one checkout lives, in daleq's home: never in the repository.
func stopStatePath(p store.Paths, session, root string) string {
	sum := sha256.Sum256([]byte(session + "\x00" + root))
	return filepath.Join(p.Root, "verify", hex.EncodeToString(sum[:8])+".json")
}

// saveStopState writes the state and drops the state of sessions long gone.
func saveStopState(path string, st stopState) error {
	if err := store.WriteJSON(path, st); err != nil {
		return err
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	old := time.Now().Add(-stateDays * 24 * time.Hour)
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(old) {
			os.Remove(filepath.Join(filepath.Dir(path), e.Name()))
		}
	}
	return nil
}
