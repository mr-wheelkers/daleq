package watch

import (
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// The ready line names the check that made the job ready (View.ReadyBy): ready_on, or one of the ready probes. A
// status from before ready_by reads as ready_on.
func TestReadyLineNamesTheCheckThatPassed(t *testing.T) {
	for by, want := range map[string]string{
		"":                "ready: ready_on matched, still running",
		model.ByReadyOn:   "ready: ready_on matched, still running",
		model.ByReadyHTTP: "ready: ready_http answered, still running",
		model.ByReadyTCP:  "ready: ready_tcp connected, still running",
		model.ByReadyCmd:  "ready: ready_cmd exited 0, still running",
	} {
		v := model.View{Job: model.Job{ID: "srv", State: model.Ready, ReadyBy: by, Request: job("db")}}
		if got, full := Line(v), "daleq job srv (db) "+want+". Check daleq_status srv."; got != full {
			t.Errorf("ready_by %q:\ngot  %q\nwant %q", by, got, full)
		}
	}
}

// A job a probe made ready is reported like one ready_on made ready: once, one poll after it was seen, not at all
// when a wait call returned the ready state, and its end is reported afterwards.
func TestProbeReadyIsReportedLikeReadyOn(t *testing.T) {
	f := newFake()
	w, out := watcher(f)
	r := job("db")
	r.ReadyTCP = "localhost:5432"
	f.add("db", model.Running, r)
	poll(t, w, out)
	f.jobs["db"].State, f.jobs["db"].ReadyBy = model.Ready, model.ByReadyTCP
	if got := poll(t, w, out); got != nil {
		t.Fatalf("reported before a wait could take it: %q", got)
	}
	got := poll(t, w, out)
	if want := "daleq job db (db) ready: ready_tcp connected, still running. Check daleq_status db."; len(got) != 1 || got[0] != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := poll(t, w, out); got != nil {
		t.Fatalf("ready reported twice: %q", got)
	}
	f.end("db", model.Cancelled, 0, "cancelled")
	poll(t, w, out)
	if got := poll(t, w, out); len(got) != 1 {
		t.Fatalf("the end after a probe's ready: %q", got)
	}

	r.ReadyTCP, r.ReadyHTTP = "", "http://localhost:3000/health"
	f.add("web", model.Running, r)
	poll(t, w, out)
	f.jobs["web"].State, f.jobs["web"].ReadyBy, f.jobs["web"].Handed = model.Ready, model.ByReadyHTTP, model.Ready
	poll(t, w, out)
	if got := poll(t, w, out); got != nil {
		t.Fatalf("a probe's ready state a wait returned was reported: %q", got)
	}
}
