package server

// Pipelines (PLAN phase 4, step 4). A job may name jobs it runs after and outputs of theirs it starts with. The
// refs are resolved to job ids at submit. A queued job waits while any of them is still active, starts once all
// succeeded (its inputs then come with the start order), and is cancelled with the reason when one of them
// failed, was cancelled, or did not produce an output it needs. So an agent can submit a whole chain at once and
// it keeps moving while the agent sleeps.

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// StageInput is an input a node unpacks before it starts a job.
type StageInput struct {
	Job  string `json:"job"`
	Name string `json:"name"`
	Blob string `json:"blob"`
	As   string `json:"as,omitempty"`
}

// resolvePipelineLocked turns the refs in After and Inputs into job ids and checks what they ask for.
func (d *Daemon) resolvePipelineLocked(r *model.Request) error {
	resolve := func(ref string) (*model.Job, error) {
		j, err := d.resolveLocked(ref)
		if err != nil {
			return nil, fmt.Errorf("after/input %q: %w", ref, err)
		}
		return j, nil
	}
	seen := map[string]bool{}
	var after []string
	for _, ref := range r.After {
		j, err := resolve(ref)
		if err != nil {
			return err
		}
		if !seen[j.ID] {
			seen[j.ID] = true
			after = append(after, j.ID)
		}
	}
	for i, in := range r.Inputs {
		j, err := resolve(in.Job)
		if err != nil {
			return err
		}
		if in.Name == "" {
			return fmt.Errorf("input from %s needs the output's name", j.ID)
		}
		declared := false
		for _, o := range j.Request.Outputs {
			declared = declared || o == in.Name
		}
		if !declared {
			return fmt.Errorf("job %s declares no output %q (it has: %s)", j.ID, in.Name, strings.Join(j.Request.Outputs, ", "))
		}
		if in.As != "" && (filepath.IsAbs(in.As) || strings.HasPrefix(filepath.Clean(in.As), "..")) {
			return fmt.Errorf("input %q: as must be a directory inside the job's cwd", in.As)
		}
		r.Inputs[i].Job = j.ID
		if !seen[j.ID] {
			seen[j.ID] = true
			after = append(after, j.ID)
		}
	}
	sort.Strings(after)
	r.After = after
	for _, o := range r.Outputs {
		if o == "" || filepath.IsAbs(o) || strings.HasPrefix(filepath.Clean(o), "..") {
			return fmt.Errorf("output %q must be a path inside the job's cwd", o)
		}
	}
	return nil
}

// depsLocked says whether a queued job's upstream jobs let it start: "" when they do; otherwise why it waits,
// or (cancel) why it never will.
func (d *Daemon) depsLocked(j *model.Job) (why string, cancel bool) {
	for _, id := range j.Request.After {
		up := d.jobs[id]
		switch {
		case up == nil:
			return "upstream " + id + " is gone (pruned)", true
		case up.State == model.Succeeded:
		case up.State.Terminal():
			return fmt.Sprintf("upstream %s %s", id, up.State), true
		default:
			return fmt.Sprintf("after %s (%s)", id, up.State), false
		}
	}
	for _, in := range j.Request.Inputs {
		if up := d.jobs[in.Job]; up != nil && up.Outputs[in.Name].Blob == "" {
			return fmt.Sprintf("upstream %s did not keep output %q", in.Job, in.Name), true
		}
	}
	return "", false
}

// stageInputsLocked lists the inputs of a job that is starting.
func (d *Daemon) stageInputsLocked(j *model.Job) []StageInput {
	var out []StageInput
	for _, in := range j.Request.Inputs {
		if up := d.jobs[in.Job]; up != nil {
			out = append(out, StageInput{Job: in.Job, Name: in.Name, Blob: up.Outputs[in.Name].Blob, As: in.As})
		}
	}
	return out
}
