package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// "failed (exit 0)" alone reads as a contradiction: the one-line state says why.
func TestOneLineStateSaysWhyAJobFailed(t *testing.T) {
	zero, one, dur := 0, 1, 743.0
	v := model.View{Job: model.Job{ID: "20261205-140413-94ef", State: model.Failed, ExitCode: &zero,
		KillReason: `output "shots/*.png" was not produced`}, DurationSec: &dur}
	if got := describeState(v); got != `failed (exit 0) in 12m23s: output "shots/*.png" was not produced` {
		t.Errorf("%q", got)
	}
	// A plain failure has its exit code and nothing to add; a timeout's state already says it.
	v.ExitCode, v.KillReason = &one, ""
	if got := describeState(v); got != "failed (exit 1) in 12m23s" {
		t.Errorf("%q", got)
	}
	v.State, v.KillReason = model.TimedOut, "timed out after 12m"
	if got := describeState(v); strings.Contains(got, ": timed out") {
		t.Errorf("%q", got)
	}
}

func TestUnknownFlagNamesTheOneMeant(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"submit", "--name", "build", "--", "echo", "hi"}, &out, &errOut); code != 64 ||
		!strings.Contains(errOut.String(), "did you mean --label?") {
		t.Errorf("%d %q", code, errOut.String())
	}
	errOut.Reset()
	if code := run([]string{"submit", "--frobnicate", "--", "echo", "hi"}, &out, &errOut); code != 64 || strings.Contains(errOut.String(), "did you mean") {
		t.Errorf("%d %q", code, errOut.String())
	}
	// A hint only where the command has that flag: list has --label too, wait has none.
	errOut.Reset()
	run([]string{"wait", "--name", "x", "abcd"}, &out, &errOut)
	if strings.Contains(errOut.String(), "did you mean") {
		t.Errorf("wait has no --label: %q", errOut.String())
	}
}
