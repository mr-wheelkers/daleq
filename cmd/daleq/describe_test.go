package main

import (
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestDescribeStateShowsProgress(t *testing.T) {
	v := model.View{Job: model.Job{State: model.Running}, Phase: "testing", Progress: &model.Progress{Label: "tests", Done: 37, Total: 120}}
	if got := describeState(v); got != "running (testing, tests 37/120)" {
		t.Errorf("got %q", got)
	}
	v.Phase, v.Progress = "", &model.Progress{Label: "targets", Done: 3}
	if got := describeState(v); got != "running (targets 3)" {
		t.Errorf("got %q", got)
	}
	v.Progress = nil
	if got := describeState(v); got != "running" {
		t.Errorf("got %q", got)
	}
}
