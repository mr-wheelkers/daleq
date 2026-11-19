//go:build !windows

package server

import (
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// A view a wait call returns with news in it (ready, or the end) marks the job as handed over, so `daleq watch`
// knows a caller has it. Status and list calls mark nothing: the watcher itself reads those.
func TestWaitMarksWhatItHandsOver(t *testing.T) {
	d := newDaemon(t, Config{})
	handed := func(id string) model.State {
		t.Helper()
		v, err := d.Status(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range d.List(10, false) {
			if l.ID == id && l.Handed != v.Handed {
				t.Fatalf("list says handed %q, status %q", l.Handed, v.Handed)
			}
		}
		return v.Handed
	}

	v, _ := d.Submit(req(t, "sleep 0.3; exit 2"))
	if w, err := d.Wait(v.ID, 50*time.Millisecond, false); err != nil || w.State.Terminal() || w.Handed != "" {
		t.Fatalf("a wait that ran out on a running job: %v %s handed %q", err, w.State, w.Handed)
	}
	for i := 0; i < 100 && !func() bool { s, _ := d.Status(v.ID); return s.State.Terminal() }(); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if h := handed(v.ID); h != "" {
		t.Fatalf("handed %q before any wait returned the end", h)
	}
	if w := waitDone(t, d, v.ID); w.Handed != model.Failed || handed(v.ID) != model.Failed {
		t.Fatalf("after a wait returned the end: %q %q", w.Handed, handed(v.ID))
	}

	// A server: a wait until ready hands over "ready"; so does a plain wait that runs out while it is ready.
	for _, untilReady := range []bool{true, false} {
		r := req(t, "echo up; sleep 30")
		r.Kind, r.ReadyOn = model.IO, "up"
		s, _ := d.Submit(r)
		if untilReady {
			if w, err := d.Wait(s.ID, 10*time.Second, true); err != nil || w.State != model.Ready || w.Handed != model.Ready {
				t.Fatalf("%v %s handed %q", err, w.State, w.Handed)
			}
		} else {
			for i := 0; i < 200 && handed(s.ID) != model.Ready; i++ {
				if _, err := d.Wait(s.ID, 50*time.Millisecond, false); err != nil {
					t.Fatal(err)
				}
			}
		}
		if h := handed(s.ID); h != model.Ready {
			t.Fatalf("until_ready=%v: handed %q", untilReady, h)
		}
		d.Cancel(s.ID)
		if w := waitDone(t, d, s.ID); w.Handed != model.Cancelled {
			t.Fatalf("handed %q after the end", w.Handed)
		}
	}
}
