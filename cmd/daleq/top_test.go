package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/voice"
)

func TestRenderTop(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) *time.Time { t := now.Add(-ago); return &t }
	zero, one := 0, 1
	took := 42.0
	exit1 := 1
	s := topSnapshot{
		Nodes: []server.NodeView{
			{NodeInfo: server.NodeInfo{ID: "mac", OS: "darwin", Arch: "arm64", CPUBudget: 8}, LastSync: now},
			{NodeInfo: server.NodeInfo{ID: "linux", OS: "linux", Arch: "amd64"}, LastSync: now.Add(-time.Minute), Lost: true},
		},
		Jobs: []model.View{
			{Job: model.Job{ID: "j-run", State: model.Running, StartedAt: at(3 * time.Minute), Node: "mac",
				Request: model.Request{Label: "ios tests", Weight: 3}, Slots: []model.SlotRef{{Pool: "sim", Index: 2}}},
				Phase: "testing", LastOutputAt: at(2 * time.Minute)},
			{Job: model.Job{ID: "j-io", State: model.Running, StartedAt: at(5 * time.Second), Node: "mac",
				Request: model.Request{Cmd: "curl -O big.zip", Kind: model.IO}}},
			{Job: model.Job{ID: "j-q2", State: model.Queued, SubmittedAt: now.Add(-time.Minute), Request: model.Request{Cmd: "second"}}, Position: &one},
			{Job: model.Job{ID: "j-q1", State: model.Queued, SubmittedAt: now.Add(-2 * time.Minute), Request: model.Request{Cmd: "first"}}, Position: &zero},
			{Job: model.Job{ID: "j-bad", State: model.Failed, ExitCode: &exit1, FinishedAt: at(10 * time.Second), Request: model.Request{Cmd: "go test ./..."}}, DurationSec: &took},
		},
		Pools: map[string]server.Pool{"sim": {Slots: []*server.Slot{
			{State: plugin.SlotReady}, {State: plugin.SlotBusy}, {State: plugin.SlotHeal}, {State: plugin.SlotBroken}}}},
	}
	out := renderTop(s, now, 0, topStyle{})
	for _, want := range []string{
		"running 2   queued 2   nodes 2 (1 lost)",
		"mac    darwin/arm64  cpu 3/8    io 1",
		"LOST, lease expired 1m00s ago",
		"j-run  testing          3m00s  mac    ios tests  sim/2  quiet 2m00s", // no progress anywhere: no column
		"j-io  running",
		"curl -O big.zip",
		"sim          1 free, 1 busy, 1 healing, 1 broken",
		"j-bad  failed 1",
		"42s",
		"10s ago",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("frame lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "j-q1") > strings.Index(out, "j-q2") {
		t.Errorf("queue not in position order:\n%s", out)
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("colour codes without colour:\n%q", out)
	}
}

func TestRenderTopProgressColumn(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) *time.Time { t := now.Add(-ago); return &t }
	zero := 0
	s := topSnapshot{
		Nodes: []server.NodeView{{NodeInfo: server.NodeInfo{ID: "mac"}, LastSync: now}},
		Jobs: []model.View{
			{Job: model.Job{ID: "j-ios", State: model.Running, StartedAt: at(3 * time.Minute), Request: model.Request{Label: "ios"}},
				Phase: "testing", Progress: &model.Progress{Label: "tests", Done: 37, Total: 120}},
			{Job: model.Job{ID: "j-bld", State: model.Running, StartedAt: at(time.Minute), Request: model.Request{Label: "build"}},
				Phase: "building", Progress: &model.Progress{Label: "targets", Done: 3}},
			{Job: model.Job{ID: "j-sh", State: model.Running, StartedAt: at(5 * time.Second), Request: model.Request{Cmd: "make"}}},
			{Job: model.Job{ID: "j-q", State: model.Queued, SubmittedAt: now.Add(-time.Minute), Request: model.Request{Cmd: "next"}}, Position: &zero},
		},
	}
	out := renderTop(s, now, 0, topStyle{})
	for _, want := range []string{
		"j-ios  testing        tests 37/120   3m00s  ios",
		"j-bld  building       targets 3      1m00s  build",
		"j-sh  running                          5s  make", // no progress: a blank column keeps the rows aligned
		"j-q  #1                            1m00s  next",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("frame lacks %q:\n%s", want, out)
		}
	}
}

func TestRenderTopEmptyAndUnreachable(t *testing.T) {
	now := time.Now()
	one := topSnapshot{Nodes: []server.NodeView{{NodeInfo: server.NodeInfo{ID: "solo"}, LastSync: now}},
		Jobs: []model.View{{Job: model.Job{ID: "j", State: model.Running, Node: "solo", Request: model.Request{Cmd: "make"}}}}}
	if out := renderTop(one, now, 0, topStyle{}); !strings.Contains(out, "j  running                 make") {
		t.Errorf("one node should have no node column:\n%s", out)
	}
	out := renderTop(topSnapshot{}, now, 0, topStyle{})
	if !strings.Contains(out, voice.Say("nothing running", "NOTHING IS RUNNING.")) || !strings.Contains(out, "queue empty") {
		t.Errorf("empty frame:\n%s", out)
	}
	out = renderTop(topSnapshot{Err: errors.New("no socket")}, now, 0, topStyle{})
	if !strings.Contains(out, "daemon unreachable: no socket") {
		t.Errorf("unreachable frame:\n%s", out)
	}
}

func TestCutVisibleIgnoresColour(t *testing.T) {
	st := topStyle{color: true}
	line := st.paint("31", "abcdef") + "ghij"
	got := cutVisible(line, 8)
	if want := "\x1b[31mabcdef\x1b[0mgh\x1b[0m"; got != want {
		t.Errorf("cutVisible = %q, want %q", got, want)
	}
	if got := cutVisible("short", 80); got != "short" {
		t.Errorf("cutVisible changed a short line: %q", got)
	}
}

func TestCompactDur(t *testing.T) {
	for d, want := range map[time.Duration]string{
		4 * time.Second: "4s", 192 * time.Second: "3m12s", 2*time.Hour + 5*time.Minute: "2h05m",
	} {
		if got := compactDur(d); got != want {
			t.Errorf("compactDur(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestHeldFor(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "0s", 45 * time.Second: "45s", 12 * time.Minute: "12m", 72*time.Minute + 20*time.Second: "1h12m"} {
		if got := heldFor(d); got != want {
			t.Errorf("%s: %q, want %q", d, got, want)
		}
	}
}
