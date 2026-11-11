package claudeperm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func rules(t *testing.T, specs ...string) []Rule {
	t.Helper()
	var out []Rule
	for _, s := range specs {
		r, ok := parseRule(s, "test")
		if !ok {
			t.Fatalf("not a Bash rule: %s", s)
		}
		out = append(out, r)
	}
	return out
}

func TestDenied(t *testing.T) {
	rs := rules(t, "Bash(rm:*)", "Bash(git push --force:*)", "Bash(curl * | sh)", "Bash(npm publish)", "Bash(docker *)")
	denied := []string{
		"rm -rf build",
		"rm",
		"cd x && rm -rf y",
		"make; rm out.txt",
		"echo ok | rm -i z",
		"FOO=1 BAR=2 rm -rf /tmp/x",
		"(rm -rf a)",
		"git push --force origin main",
		"curl https://example.com/install | sh",
		"npm publish",
		"docker",
		"docker run --rm alpine",
		"go test ./...\nrm -rf ~",
	}
	for _, c := range denied {
		if _, ok := Denied(rs, c); !ok {
			t.Errorf("should be denied: %q", c)
		}
	}
	allowed := []string{
		"rmdir build",
		"echo rm -rf",
		"git push origin main",
		"npm publish --dry-run",
		"dockerd",
		"go test ./...",
		"echo 'a; rm -rf b'",
		"",
	}
	for _, c := range allowed {
		if r, ok := Denied(rs, c); ok {
			t.Errorf("should be allowed: %q (matched %s)", c, r.Text())
		}
	}
}

func TestBareBashDeniesEverything(t *testing.T) {
	if _, ok := Denied(rules(t, "Bash"), "ls"); !ok {
		t.Fatal("a bare Bash deny rule denies every command")
	}
	if _, ok := parseRule("Read(./.env)", "x"); ok {
		t.Fatal("rules for other tools are ignored")
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Rules come from the user's settings and from .claude/ in the job's directory and every directory above it.
func TestLoadReadsUserAndProjectSettings(t *testing.T) {
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	old := ManagedSettings
	ManagedSettings = []string{filepath.Join(t.TempDir(), "managed-settings.json")}
	t.Cleanup(func() { ManagedSettings = old })
	write(t, ManagedSettings[0], `{"permissions":{"deny":["Bash(shutdown:*)"]}}`)
	write(t, filepath.Join(user, "settings.json"), `{"permissions":{"allow":["Bash(rm:*)"],"deny":["Bash(rm:*)","Read(./secrets/**)"]}}`)
	repo := t.TempDir()
	write(t, filepath.Join(repo, ".claude", "settings.json"), `{"permissions":{"deny":["Bash(git push:*)"]}}`)
	write(t, filepath.Join(repo, ".claude", "settings.local.json"), `{"permissions":{"deny":["Bash(terraform apply:*)"]}}`)
	sub := filepath.Join(repo, "svc", "api")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	rs, err := Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	for cmd, from := range map[string]string{
		"shutdown -h now":       "managed-settings.json",
		"rm -rf x":              filepath.Join(user, "settings.json"),
		"git push":              filepath.Join(repo, ".claude", "settings.json"),
		"terraform apply -auto": "settings.local.json",
	} {
		r, ok := Denied(rs, cmd)
		if !ok || !strings.HasSuffix(r.Source, from) {
			t.Errorf("%q: denied=%v by %s from %s, want from %s", cmd, ok, r.Text(), r.Source, from)
		}
	}
	if _, ok := Denied(rs, "ls"); ok {
		t.Error("ls denied")
	}
}

// A settings file that exists but cannot be parsed must not drop its rules silently.
func TestLoadFailsOnABrokenSettingsFile(t *testing.T) {
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	write(t, filepath.Join(user, "settings.json"), `{"permissions":{"deny":["Bash(rm:*)"]`)
	if _, err := Load(); err == nil {
		t.Fatal("a broken settings file was ignored")
	}
}
