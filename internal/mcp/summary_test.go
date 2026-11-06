package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestSummaryCarriesProgress(t *testing.T) {
	v := model.View{Job: model.Job{ID: "j", State: model.Running}, Phase: "testing",
		Progress: &model.Progress{Label: "tests", Done: 37, Total: 120}}
	out, _ := json.Marshal(summarize(v))
	if !strings.Contains(string(out), `"progress":{"label":"tests","done":37,"total":120}`) {
		t.Fatalf("%s", out)
	}
	v.Progress = nil
	if out, _ = json.Marshal(summarize(v)); strings.Contains(string(out), "progress") {
		t.Fatalf("no progress reported, none shown: %s", out)
	}
}
