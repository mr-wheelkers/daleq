package projinit

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

// The plugin's hook and the one `daleq init --no-plugin` writes must run for the same tools: the shells, and the
// file tools the test guard reads.
func TestThePluginHookMatchesTheSameTools(t *testing.T) {
	data, err := os.ReadFile("../../hooks/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
			}
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &f); err != nil || len(f.Hooks.PreToolUse) == 0 {
		t.Fatalf("hooks.json: %v", err)
	}
	if got := f.Hooks.PreToolUse[0].Matcher; got != HookMatcher {
		t.Fatalf("hooks.json matches %q, init writes %q", got, HookMatcher)
	}
	re := regexp.MustCompile(HookMatcher)
	for tool, want := range map[string]bool{"Bash": true, "PowerShell": true, "Edit": true, "Write": true,
		"MultiEdit": true, "NotebookEdit": true, "Read": false, "BashOutput": false, "mcp__x__Edit": false} {
		if re.MatchString(tool) != want {
			t.Errorf("%s: matched = %v", tool, !want)
		}
	}
}
