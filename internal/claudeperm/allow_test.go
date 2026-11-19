package claudeperm

import (
	"os"
	"path/filepath"
	"testing"
)

// settings puts managed policy and the user's settings in temporary directories and returns a project directory.
func settings(t *testing.T, managed, user string) (project string) {
	t.Helper()
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	old := ManagedSettings
	ManagedSettings = []string{filepath.Join(t.TempDir(), "managed-settings.json")}
	t.Cleanup(func() { ManagedSettings = old })
	if managed != "" {
		write(t, ManagedSettings[0], managed)
	}
	if user != "" {
		write(t, filepath.Join(userDir, "settings.json"), user)
	}
	return filepath.Join(t.TempDir(), "work", "app")
}

func covered(rs []Rule, cmd string) bool {
	for _, r := range rs {
		if r.Covers(cmd) {
			return true
		}
	}
	return false
}

// Allow rules grant, so they are taken only from the files Claude Code reads for the session: not from a parent
// directory, not from a subdirectory, not from settings.local.json next to the user's settings.
func TestLoadAllowReadsOnlyTheSessionsOwnFiles(t *testing.T) {
	project := settings(t, `{"permissions":{"allow":["Bash(managed:*)"]}}`,
		`{"permissions":{"allow":["Bash(user:*)","Read"],"deny":["Bash(denied:*)"],"ask":["Bash(asked:*)"]}}`)
	write(t, filepath.Join(project, ".claude", "settings.json"), `{"permissions":{"allow":["Bash(project *)"]}}`)
	write(t, filepath.Join(project, ".claude", "settings.local.json"), `{"permissions":{"allow":["Bash(local)"]}}`)
	write(t, filepath.Join(filepath.Dir(project), ".claude", "settings.json"), `{"permissions":{"allow":["Bash(parent:*)"]}}`)
	write(t, filepath.Join(project, "web", ".claude", "settings.json"), `{"permissions":{"allow":["Bash(sub:*)"]}}`)
	write(t, filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.local.json"), `{"permissions":{"allow":["Bash(userlocal:*)"]}}`)
	rs, err := LoadAllow(project)
	if err != nil {
		t.Fatal(err)
	}
	for cmd, want := range map[string]bool{
		"managed x": true, "user x": true, "project x": true, "project": true, "local": true,
		"local x": false, "parent x": false, "sub x": false, "userlocal x": false, "denied x": false, "asked x": false,
		"users x": false, "x user": false, "ls": false,
	} {
		if got := covered(rs, cmd); got != want {
			t.Errorf("%q covered = %v, want %v", cmd, got, want)
		}
	}
	// Without a project, the project's files are not guessed at.
	rs, err = LoadAllow("")
	if err != nil || covered(rs, "project x") || !covered(rs, "user x") {
		t.Errorf("no project: %v, %v", rs, err)
	}
}

// Covers matches the command as it stands: it does not look inside a compound command as DeniedIn does.
func TestCoversTakesTheCommandWhole(t *testing.T) {
	rs := rules(t, "Bash(daleq submit:*)")
	if !covered(rs, "daleq submit --kind io -- npm run dev") || covered(rs, "cd x && daleq submit -- make") ||
		covered(rs, "env daleq submit -- make") || covered(rs, "DALEQ submit -- make") {
		t.Error("Covers must match the whole command, case and all")
	}
	if !covered(rules(t, "Bash"), "anything") {
		t.Error("a bare Bash allow rule covers every command")
	}
}

func TestLoadAllowWithManagedRulesOnly(t *testing.T) {
	for _, managed := range []string{
		`{"allowManagedPermissionRulesOnly":true,"permissions":{"allow":["Bash(managed:*)"]}}`,
		`{"permissions":{"allowManagedPermissionRulesOnly":true,"allow":["Bash(managed:*)"]}}`,
	} {
		project := settings(t, managed, `{"permissions":{"allow":["Bash(user:*)"]}}`)
		write(t, filepath.Join(project, ".claude", "settings.json"), `{"permissions":{"allow":["Bash(project:*)"]}}`)
		rs, err := LoadAllow(project)
		if err != nil || !covered(rs, "managed x") || covered(rs, "user x") || covered(rs, "project x") {
			t.Errorf("%s: %v, %v", managed, rs, err)
		}
	}
}

func TestAskAndAllowFailOnBrokenSettings(t *testing.T) {
	project := settings(t, "", `{"permissions":{"allow":["Bash(a:*)"],"ask":["Bash(git push:*)"]}}`)
	rs, err := LoadAsk(project)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Denied(rs, "cd x && git push origin main"); !ok {
		t.Error("ask rules are matched part by part, like deny rules")
	}
	if _, ok := Denied(rs, "a x"); ok {
		t.Error("an allow rule was read as an ask rule")
	}
	write(t, filepath.Join(project, ".claude", "settings.json"), `{"permissions":{"ask":"Bash(x)","allow":{}}}`)
	if _, err := LoadAsk(project); err == nil {
		t.Error("an ask list of the wrong type was ignored")
	}
	if _, err := LoadAllow(project); err == nil {
		t.Error("an allow list of the wrong type was ignored")
	}
	write(t, filepath.Join(project, ".claude", "settings.json"), `{`)
	if _, err := LoadAllow(project); err == nil {
		t.Error("a broken settings file was ignored")
	}
	write(t, ManagedSettings[0], `{`)
	if _, err := LoadAllow(""); err == nil {
		t.Error("a broken managed settings file was ignored")
	}
}
