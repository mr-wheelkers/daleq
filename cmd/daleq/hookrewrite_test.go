package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/claudeperm"
	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/hook"
)

// TestSubmitTakesWhatTheHookRewrites follows a command the PreToolUse hook rewrites all the way: the hook's line
// goes through sh, as the Bash tool runs it, and what `daleq` is given there goes to submit. Submit must take
// every flag (a made-up one is exit 64) and build the job's command from the words after --; that command, run
// by the job's shell, must give the program the arguments the original line gave it.
func TestSubmitTakesWhatTheHookRewrites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook does not rewrite on Windows")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Setenv("DALEQ_HOOK", "")
	t.Setenv("DALEQ_HOME", t.TempDir())
	old := claudeperm.ManagedSettings
	claudeperm.ManagedSettings = nil
	t.Cleanup(func() { claudeperm.ManagedSettings = old })
	if err := os.WriteFile(filepath.Join(user, "settings.json"), []byte(`{"permissions":{"allow":["Bash(daleq submit:*)"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stand-ins that print their arguments as JSON: the test binary itself, under the names the lines call.
	bin := t.TempDir()
	for _, prog := range []string{"daleq", "npm", "python3", "tsc"} {
		if err := os.Symlink(self, filepath.Join(bin, prog)); err != nil {
			t.Skip("cannot link the stand-in programs: ", err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	argv := func(line string) []string {
		c := exec.Command("sh", "-c", line)
		c.Env = append(os.Environ(), "DALEQ_TEST_ARGV=1")
		out, err := c.Output()
		var args []string
		if err != nil || json.Unmarshal(out, &args) != nil {
			t.Fatalf("sh -c %q: %v\n%s", line, err, out)
		}
		return args
	}
	for _, cmd := range []string{
		"npm run dev",
		`npm run dev -- --host "0.0.0.0" --port=3000 a,b %c`,
		"npm run dev --kind cpu --no-such-flag -- --shell cmd",
		"python3 -m http.server 8000",
		"tsc -w -p .",
	} {
		in, _ := json.Marshal(map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": cmd}})
		var stdout, stderr bytes.Buffer
		if code := hook.PreToolUse(bytes.NewReader(in), &stdout, &stderr); code != 0 || stdout.Len() == 0 {
			t.Fatalf("%q was not rewritten: exit %d %s", cmd, code, stderr.String())
		}
		var out struct {
			H struct {
				Input struct {
					Command string `json:"command"`
				} `json:"updatedInput"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		given := argv(out.H.Input.Command) // what `daleq` gets from the shell
		if len(given) < 2 || given[0] != "submit" {
			t.Fatalf("%q became %q", cmd, out.H.Input.Command)
		}
		// No daemon is running and this client starts none, so a submit that got past its flags ends unreachable
		// (4); one that did not is a usage error (64).
		var o, e strings.Builder
		code, err := submit(client.Client{}, given[1:], &o, &e)
		if code != 4 || err == nil || client.IsUsage(err) {
			t.Errorf("submit refused %q: %d %v %s", given, code, err, e.String())
		}
		// The job's command, as submit builds it from the words after --.
		i := 0
		for given[i] != "--" {
			i++
		}
		job, _, err := commandFor(given[i+1:], "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if got, want := argv(job), argv(cmd); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("%q runs as the job %q with arguments %q, want %q", cmd, job, got, want)
		}
	}
}
