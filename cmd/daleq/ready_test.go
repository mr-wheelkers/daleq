package main

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestStatusSaysWhichCheckMadeTheJobReady(t *testing.T) {
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	v := model.View{Job: model.Job{ID: "20261119-100000-abcd", State: model.Ready, SubmittedAt: at, StartedAt: &at, ReadyAt: &at,
		ReadyBy: model.ByReadyHTTP, Request: model.Request{Cmd: "npm run dev", Cwd: "/w"}}}
	var out bytes.Buffer
	printView(&out, v, false)
	if !strings.Contains(out.String(), "  ready: 2026-11-19T10:00:00Z\n  ready by: ready_http answered\n") {
		t.Fatalf("%s", out.String())
	}
	v.ReadyBy = "" // a job an older daleq ran
	out.Reset()
	printView(&out, v, false)
	if strings.Contains(out.String(), "ready by") {
		t.Fatalf("%s", out.String())
	}
}

func TestSubmitHelpListsTheReadyProbes(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"submit", "--help"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	for _, w := range []string{"--ready-http URL", "--ready-tcp HOST:PORT", "--ready-cmd CMD", "ready_hosts"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("help lacks %q", w)
		}
	}
}

// ready_cmd runs under the job's shell, so its shell syntax pins the job to that shell family too.
func TestReadyCmdSyntaxPinsTheShellFamily(t *testing.T) {
	want := "sh"
	if runtime.GOOS == "windows" {
		want = "cmd"
	}
	if got := shellFamily(model.Request{Cmd: "serve", ReadyCmd: "test -f up && curl -fs localhost:1"}); got != want {
		t.Fatalf("got %q", got)
	}
	if got := shellFamily(model.Request{Cmd: "serve", ReadyCmd: "pg_isready -q"}); got != "" {
		t.Fatalf("plain words pinned %q", got)
	}
}
