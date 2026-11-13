//go:build !windows

package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestServerWithoutTimeoutGetsCheckInsInsteadOfTheWallClock(t *testing.T) {
	d := newDaemon(t, Config{})
	r := model.Request{Cmd: "true", Cwd: t.TempDir(), ReadyOn: "ready", Key: "-"}
	if got, _ := d.normalize(r); got.CheckInSec == nil || *got.CheckInSec != model.DefaultCheckInSec || got.TimeoutSec != d.Config.MaxTimeoutSec {
		t.Fatalf("server: check-in %v, timeout %d", got.CheckInSec, got.TimeoutSec)
	}
	r.TimeoutSec = 600 // an explicit timeout keeps the old behaviour
	if got, _ := d.normalize(r); got.CheckInSec != nil || got.TimeoutSec != 600 {
		t.Fatalf("explicit timeout: check-in %v, timeout %d", got.CheckInSec, got.TimeoutSec)
	}
	r.TimeoutSec, r.ReadyOn = 0, ""
	if got, _ := d.normalize(r); got.CheckInSec != nil || got.TimeoutSec != model.DefaultTimeoutSec {
		t.Fatalf("not a server: check-in %v, timeout %d", got.CheckInSec, got.TimeoutSec)
	}
}

func checkInServer(t *testing.T, d *Daemon, session string) model.View {
	t.Helper()
	one := 1
	v, err := d.Submit(model.Request{Cmd: "echo ready; sleep 60", Cwd: t.TempDir(), ReadyOn: "ready", Key: "-",
		CheckInSec: &one, Session: session, Label: "dev server"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCheckInKeepsWhenTheSessionSaysKeepAndStopsOnStop(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	answers := []string{"KEEP", "It is not used any more.\n\nSTOP"}
	old := checkInAsk
	checkInAsk = func(_ context.Context, session, question, _ string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, session+": "+question)
		a := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		return a, nil
	}
	t.Cleanup(func() { checkInAsk = old })
	d := newDaemon(t, Config{})
	v := checkInServer(t, d, "sess-1")
	v = waitDone(t, d, v.ID)
	if v.State != model.Cancelled || !strings.Contains(v.KillReason, "the session said it is no longer needed") {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 || !strings.HasPrefix(asked[0], "sess-1: daleq: job "+v.ID+" (dev server: echo ready") ||
		!strings.Contains(asked[0], "KEEP") || !strings.Contains(asked[0], "STOP") {
		t.Fatalf("asked %q", asked)
	}
	events := ""
	for _, e := range v.Events {
		events += e.What + "\n"
	}
	if !strings.Contains(events, "kept by the session") {
		t.Fatalf("events:\n%s", events)
	}
}

func TestCheckInStopsAJobNobodyKeeps(t *testing.T) {
	old := CheckInGrace
	CheckInGrace = time.Second
	t.Cleanup(func() { CheckInGrace = old })
	d := newDaemon(t, Config{})
	v := checkInServer(t, d, "") // no session to ask

	// daleq keep answers the question before the grace runs out; then nobody answers the next one.
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, _ := d.Status(v.ID)
		if s.CheckIn != nil && s.CheckIn.AskedAt != nil {
			if note := model.CheckInNote(s.Job); !strings.Contains(note, "unless kept (daleq keep "+v.ID+")") {
				t.Fatalf("note %q", note)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never asked")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if k, err := d.Keep(v.ID); err != nil || k.CheckIn.AskedAt != nil || k.CheckIn.KeptAt == nil {
		t.Fatalf("keep: %v %+v", err, k.CheckIn)
	}
	v = waitDone(t, d, v.ID)
	if v.State != model.Cancelled || !strings.Contains(v.KillReason, "not confirmed still needed") || v.CheckIn.Asked != 2 {
		t.Fatalf("%s %q %+v", v.State, v.KillReason, v.CheckIn)
	}
	if _, err := d.Keep(v.ID); err == nil {
		t.Fatal("keeping a finished job should fail")
	}
}
