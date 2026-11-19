package server

import "github.com/mr-wheelkers/daleq/internal/model"

// handLocked notes that a wait call is about to return j's state to its caller. Only news counts: ready, or a
// final state. `daleq watch` reads it (View.Handed) to leave out what a waiting agent was told already.
func (d *Daemon) handLocked(j *model.Job) {
	if !j.State.Terminal() && j.State != model.Ready {
		return
	}
	if d.handedTo == nil {
		d.handedTo = map[string]model.State{}
	}
	d.handedTo[j.ID] = j.State
}

// handed is Status for a wait that ran out of time: the view it returns is noted as handed over, like any other
// a wait returns.
func (d *Daemon) handed(ref string) (model.View, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j, err := d.resolveLocked(ref)
	if err != nil {
		return model.View{}, err
	}
	d.handLocked(j)
	return d.viewLocked(j), nil
}
