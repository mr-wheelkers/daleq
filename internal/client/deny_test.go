package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// A job whose command (or notify command) matches a Claude Code Bash deny rule is refused before it reaches the
// daemon: daleq must not be a way around the rules the user wrote for Bash.
func TestSubmitHonoursClaudeCodeDenyRules(t *testing.T) {
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	if err := os.WriteFile(filepath.Join(user, "settings.json"), []byte(`{"permissions":{"deny":["Bash(rm:*)"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// No daemon is reachable and none may be started: a refused job must never get that far.
	cl := Client{Paths: store.Paths{Root: t.TempDir()}}
	for _, j := range []model.Request{
		{Cmd: "make && rm -rf build", Cwd: t.TempDir()},
		{Cmd: "true", Notify: "rm -f done.flag", Cwd: t.TempDir()},
	} {
		_, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &j})
		if err == nil || !strings.Contains(err.Error(), "Bash(rm:*)") || !IsUsage(err) {
			t.Errorf("%q / notify %q: %v", j.Cmd, j.Notify, err)
		}
	}
	// An allowed command goes on to the daemon (unreachable here, so a different error).
	j := model.Request{Cmd: "make", Cwd: t.TempDir()}
	if _, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &j}); IsUsage(err) || err != nil && strings.Contains(err.Error(), "Claude Code") {
		t.Fatalf("allowed command refused: %v", err)
	}
}
