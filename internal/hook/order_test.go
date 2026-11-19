package hook

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// The test guard (#52) and the rewrite (#43) share the path of a Bash call. The order is: the guard, then the rules
// for commands that wait, then Claude Code's deny and ask rules, then the rewrite; and no rewrite is ever produced
// for a command the guard turns away.
func TestGuardComesBeforeDenyRulesAndTheRewrite(t *testing.T) {
	dir := guardRepo(t)
	claude(t, `{"permissions":{"allow":["Bash(daleq submit:*)"],"deny":["Bash(npm run preview:*)"]}}`)
	input := func(tool, cmd string) []byte {
		data, err := json.Marshal(map[string]any{"session_id": "s", "hook_event_name": "PreToolUse",
			"permission_mode": "default", "cwd": dir, "tool_name": tool,
			"tool_input": map[string]any{"command": cmd, "description": "what it does"}})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	const (
		guard   = "Blocked by daleq's test guard"
		waiting = "Blocked by the daleq hook"
	)
	cases := []struct {
		name  string
		tool  string
		cmd   string
		hook  string // DALEQ_HOOK
		tests string // DALEQ_GUARD_TESTS
		want  string // "pass", "rewrite", or the start of the message of a deny
	}{
		// A watcher the hook would rewrite, told to write snapshots again: the guard turns it away.
		{"guard before the rewrite", "Bash", "vitest --watch -u", "", "", guard},
		{"with npx in front", "Bash", "npx vitest --watch --update", "", "", guard},
		{"in strict and deny mode", "Bash", "vitest --watch -u", "strict,deny", "", guard},
		{"with the hook off", "Bash", "vitest --watch -u", "off", "", guard},
		// With tests in scope (the user's switch) it is a watcher like any other.
		{"tests in scope: rewritten", "Bash", "vitest --watch -u", "", "off", "rewrite"},
		// The guard does not stand in the way of a rewrite it has nothing against.
		{"a watcher the guard allows", "Bash", "vitest --watch", "", "", "rewrite"},
		{"a dev server", "Bash", "npm run dev", "", "", "rewrite"},
		// Claude Code's deny rules come before the rewrite, and DALEQ_HOOK=deny turns it off.
		{"a deny rule", "Bash", "npm run preview", "", "", waiting},
		{"DALEQ_HOOK=deny", "Bash", "npm run dev", "deny", "", waiting},
		// A command that both the guard and the waiting rules turn away gets the guard's answer.
		{"guard before the waiting rules", "Bash", "tail -f build.log > pkg/a_test.go", "", "", guard},
		{"the waiting rules alone", "Bash", "tail -f build.log", "", "", waiting},
		// PowerShell is never rewritten, and guarded like Bash.
		{"PowerShell, guarded", "PowerShell", "Remove-Item pkg/a_test.go", "", "", guard},
		{"PowerShell, waiting", "PowerShell", "npm run dev", "", "", waiting},
		{"nothing against it", "Bash", "go test ./...", "", "", "pass"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("DALEQ_HOOK", c.hook)
			t.Setenv(GuardEnv, c.tests)
			var stdout, stderr bytes.Buffer
			code := Run(bytes.NewReader(input(c.tool, c.cmd)), &stdout, &stderr)
			switch c.want {
			case "pass":
				if code != 0 || stdout.Len() > 0 || stderr.Len() > 0 {
					t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
				}
			case "rewrite":
				what, command, _ := hookOutcome(t, code, stdout.String(), stderr.String())
				if what != "rewrite" || !strings.HasSuffix(command, " -- "+c.cmd) {
					t.Fatalf("%s: %q (stderr %q)", what, command, stderr.String())
				}
			default:
				if code != 2 || stdout.Len() > 0 || !strings.HasPrefix(stderr.String(), c.want) {
					t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
				}
				for _, other := range []string{guard, waiting} {
					if other != c.want && strings.Contains(stderr.String(), other) {
						t.Fatalf("two answers in one: %q", stderr.String())
					}
				}
			}
		})
	}

	// The rewrite itself asks the guard, so the order of Run is not the only thing that holds it back: PreToolUse
	// called on its own turns the command away with its own message instead of rewriting it.
	t.Setenv("DALEQ_HOOK", "")
	t.Setenv(GuardEnv, "")
	var stdout, stderr bytes.Buffer
	if code := PreToolUse(bytes.NewReader(input("Bash", "vitest --watch -u")), &stdout, &stderr); code != 2 ||
		stdout.Len() > 0 || !strings.HasPrefix(stderr.String(), waiting) {
		t.Fatalf("PreToolUse alone: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	if rewrite(input("Bash", "vitest --watch -u"), "Bash", "vitest --watch -u") != nil {
		t.Fatal("a rewrite for a command the guard turns away")
	}
	if rewrite(input("Bash", "vitest --watch"), "Bash", "vitest --watch") == nil {
		t.Fatal("no rewrite for a watcher the guard allows")
	}

	// The guard switched on by the user's environment alone (no [guard] in the project) holds the rewrite back too.
	plain := t.TempDir()
	writeFile(t, filepath.Join(plain, "web", "app.test.ts"), "it('works', () => {})\n")
	t.Setenv(GuardEnv, "on")
	data, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "permission_mode": "default", "cwd": plain,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "vitest --watch -u"}})
	stdout.Reset()
	stderr.Reset()
	if code := Run(bytes.NewReader(data), &stdout, &stderr); code != 2 || stdout.Len() > 0 || !strings.HasPrefix(stderr.String(), guard) {
		t.Fatalf("DALEQ_GUARD_TESTS=on: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}
