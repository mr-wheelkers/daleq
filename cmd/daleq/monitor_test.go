package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The plugin's monitor file is strict in Claude Code: an entry with a key it does not know keeps the whole plugin
// from loading. It runs `daleq watch`, found on PATH like the hook and the MCP server.
func TestPluginMonitorsFileIsStrictAndRunsWatch(t *testing.T) {
	data, err := os.ReadFile("../../monitors/monitors.json")
	if err != nil {
		t.Fatal(err)
	}
	var monitors []struct {
		Name        string `json:"name"`
		Command     string `json:"command"`
		Description string `json:"description"`
		When        string `json:"when"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&monitors); err != nil {
		t.Fatalf("monitors.json: %v", err)
	}
	if len(monitors) != 1 {
		t.Fatalf("%d monitors, want 1", len(monitors))
	}
	m := monitors[0]
	if m.Name == "" || m.Description == "" {
		t.Errorf("name and description are required: %+v", m)
	}
	if m.When != "always" && !strings.HasPrefix(m.When, "on-skill-invoke:") {
		t.Errorf("when = %q", m.When)
	}
	if strings.Contains(m.Command, "${user_config.") {
		t.Errorf("a monitor command cannot use user config: %q", m.Command)
	}
	args := strings.Fields(m.Command)
	if len(args) < 2 || args[0] != "daleq" || args[1] != "watch" {
		t.Fatalf("command = %q, want daleq watch …", m.Command)
	}
	// Its flags are ones watch knows: a typo would end the monitor at once, in every session.
	var out, errb bytes.Buffer
	if code := run(append(args[1:], "--help"), &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	for _, a := range args[2:] {
		if strings.HasPrefix(a, "-") && !strings.Contains(out.String(), strings.SplitN(a, "=", 2)[0]) {
			t.Errorf("daleq watch has no flag %s", a)
		}
	}
}
