package mcp

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// schemaOf returns the properties of a tool's input schema, with their descriptions.
func schemaOf(t *testing.T, tool string) map[string]string {
	t.Helper()
	for _, x := range tools() {
		m := x.(map[string]any)
		if m["name"] != tool {
			continue
		}
		out := map[string]string{}
		for k, v := range m["inputSchema"].(map[string]any)["properties"].(map[string]any) {
			out[k], _ = v.(map[string]any)["description"].(string)
		}
		return out
	}
	t.Fatalf("no tool %s", tool)
	return nil
}

// requestTags are the JSON names of model.Request's fields: what a daleq_submit argument decodes into.
func requestTags() map[string]bool {
	tags := map[string]bool{}
	rt := reflect.TypeOf(model.Request{})
	for i := 0; i < rt.NumField(); i++ {
		if tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]; tag != "" && tag != "-" {
			tags[tag] = true
		}
	}
	return tags
}

// The arguments reuse_on (#44), ready_http, ready_tcp, ready_cmd (#45) and since, until, context (#46) came from
// three branches. The strict check knows them all in one call, each decodes into the request the daemon gets, and
// what a result reports (ready_by, reuse_fallback, window, handed) is not taken as an argument.
func TestStrictArgumentsKnowEveryNewArgumentTogether(t *testing.T) {
	submit := `{"cmd":"serve","cwd":"/x","kind":"io","reuse_on":["**/*.go","go.mod"],"ready_on":"listening",
		"ready_http":"http://localhost:3000/health","ready_tcp":"localhost:5432","ready_cmd":"pg_isready -q",
		"check_in_sec":0,"timeout_sec":60,"force":true,"wait_sec":5}`
	checked, err := checkArgs("daleq_submit", json.RawMessage(submit))
	if err != nil {
		t.Fatal(err)
	}
	var r model.Request
	if err := json.Unmarshal(checked, &r); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.ReuseOn, []string{"**/*.go", "go.mod"}) || r.ReadyOn != "listening" || r.ReadyHTTP != "http://localhost:3000/health" ||
		r.ReadyTCP != "localhost:5432" || r.ReadyCmd != "pg_isready -q" || !r.HasReadyCheck() || r.CheckInSec == nil || !r.Force {
		t.Fatalf("an argument was dropped on the way to the request: %+v", r)
	}
	if _, err := checkArgs("daleq_logs", json.RawMessage(`{"ref":"x","grep":"FAIL","context":3,"context_before":1,
		"context_after":5,"since":"+90s","until":"12:03","offset":10,"max_bytes":4096}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := checkArgs("daleq_logs", json.RawMessage(`{"ref":"x","tail_lines":20,"since":"2m"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := checkArgs("daleq_wait", json.RawMessage(`{"ref":"x","until_ready":true,"max_seconds":5}`)); err != nil {
		t.Fatal(err)
	}

	// Every daleq_submit argument reaches the request, apart from the three the tool handles itself: none is
	// accepted by the check and then lost in decoding.
	own := map[string]bool{"task_args": true, "pipefail": true, "wait_sec": true}
	tags := requestTags()
	var lost []string
	for name := range schemaOf(t, "daleq_submit") {
		if !tags[name] && !own[name] {
			lost = append(lost, name)
		}
	}
	sort.Strings(lost)
	if len(lost) > 0 {
		t.Errorf("daleq_submit lists arguments the request has no field for: %v", lost)
	}

	// What results carry is not an argument.
	for tool, names := range map[string][]string{
		"daleq_submit": {"ready_by", "reuse_fallback", "handed", "ready_hosts", "since", "context"},
		"daleq_logs":   {"window", "reuse_on", "ready_http", "before", "after"},
		"daleq_wait":   {"ready_by", "since"},
		"daleq_status": {"handed", "until_ready"},
	} {
		for _, name := range names {
			args := map[string]any{"ref": "x", name: "x"}
			if tool == "daleq_submit" {
				args = map[string]any{"cmd": "x", name: "x"}
			}
			raw, _ := json.Marshal(args)
			if _, err := checkArgs(tool, raw); err == nil || !strings.Contains(err.Error(), "unknown argument "+name+" for "+tool) {
				t.Errorf("%s took %s as an argument: %v", tool, name, err)
			}
		}
	}
}

// The descriptions of the arguments that touch each other say the same thing: what makes a job a server, what a
// server's wall clock is, and what a reused result is keyed on.
func TestToolDescriptionsAgree(t *testing.T) {
	submit, wait, logs := schemaOf(t, "daleq_submit"), schemaOf(t, "daleq_wait"), schemaOf(t, "daleq_logs")
	for name, wants := range map[string][]string{
		// A probe makes a server as ready_on does, everywhere a server is described.
		"ready_http":   {"server like ready_on", "ready_by"},
		"check_in_sec": {"ready_on or a ready probe"},
		"keep_awake":   {"ready_on or a ready probe"},
		// The wall clock: 1800 by default, but not for a server, which ready_on describes.
		"timeout_sec": {"default 1800", "ready_on or a ready probe", "no default"},
		"ready_on":    {"Without timeout_sec a server runs until it is no longer needed"},
		// Reuse: the whole tree unless reuse_on narrows it; force overrides either.
		"reuse_on": {"default: the whole tree", "reuse_fallback"},
		"key":      {"the source tree"},
		"force":    {"Run again"},
	} {
		for _, want := range wants {
			if !strings.Contains(submit[name], want) {
				t.Errorf("daleq_submit %s does not say %q: %s", name, want, submit[name])
			}
		}
	}
	if !strings.Contains(wait["until_ready"], "ready_on or a ready probe") {
		t.Errorf("daleq_wait until_ready: %s", wait["until_ready"])
	}
	// daleq_logs: context belongs to grep, and the window to all three ways of reading.
	for _, name := range []string{"context", "context_before", "context_after"} {
		if !strings.HasPrefix(logs[name], "With grep") {
			t.Errorf("daleq_logs %s: %s", name, logs[name])
		}
	}
	if !strings.Contains(logs["until"], "same forms as since") {
		t.Errorf("daleq_logs until: %s", logs["until"])
	}
	// No description still calls ready_on the only way to be ready.
	for tool, props := range map[string]map[string]string{"daleq_submit": submit, "daleq_wait": wait} {
		for name, d := range props {
			if strings.Contains(d, "servers (ready_on)") || strings.Contains(d, "for ready_on without") {
				t.Errorf("%s %s names ready_on alone: %s", tool, name, d)
			}
		}
	}
	if !strings.Contains(instructions, "ready_http, ready_tcp, ready_cmd") {
		t.Error("the server's instructions do not name the ready probes")
	}
}
