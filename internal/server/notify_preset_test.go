package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestClaudePresetRunsClaudeWithoutAShell(t *testing.T) {
	exit := 1
	j := &model.Job{ID: "20260101-000000-abcd", State: model.Failed, ExitCode: &exit, KillReason: "fail_on matched: x",
		Request: model.Request{Notify: "claude", Session: "sess-1", Label: "tests"}}
	c := notifyCommand(j)
	if name := strings.TrimSuffix(strings.ToLower(filepath.Base(c.Path)), ".exe"); name != "claude" && c.Err == nil {
		t.Fatalf("runs %s", c.Path)
	}
	want := "daleq job 20260101-000000-abcd (tests) finished: failed (exit 1). fail_on matched: x. Check it with daleq_status 20260101-000000-abcd before continuing."
	if len(c.Args) != 5 || c.Args[1] != "--resume" || c.Args[2] != "sess-1" || c.Args[3] != "-p" || c.Args[4] != want {
		t.Fatalf("%q", c.Args)
	}
	j.Request.Label, j.KillReason = "", ""
	if got := claudeReport(j); got != "daleq job 20260101-000000-abcd finished: failed (exit 1). Check it with daleq_status 20260101-000000-abcd before continuing." {
		t.Fatal(got)
	}
}
