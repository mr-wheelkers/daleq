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

// Every way past a deny rule that the cross-platform test round found, on each shell that would run it.
func TestDeniedSeesThroughShellSyntax(t *testing.T) {
	rs := rules(t, "Bash(rm:*)", "Bash(del:*)", "Bash(Remove-Item:*)", "Bash(curl:*)")
	for cmd, shells := range map[string][]string{
		// sh
		"echo $(rm -f victim)":               {Sh},
		"echo `rm -f victim`":                {Sh},
		"echo \"$(rm -f victim)\"":           {Sh},
		"cat <(rm -f victim)":                {Sh},
		"FOO=1 command rm -f victim":         {Sh},
		"if true; then rm -f victim; fi":     {Sh},
		"while false; do rm -f victim; done": {Sh},
		"time rm -f victim":                  {Sh},
		"nohup rm -f victim":                 {Sh},
		"env rm -f victim":                   {Sh},
		"env -i A=1 rm -f victim":            {Sh},
		"nice -n 5 rm -f victim":             {Sh},
		"sudo -u bob rm -f victim":           {Sh},
		"timeout 10 rm -f victim":            {Sh},
		"xargs rm -f <<< victim":             {Sh},
		"xargs -I {} rm {} < list":           {Sh},
		"/bin/rm -f victim":                  {Sh},
		"sh -c \"rm -f victim\"":             {Sh},
		"bash -lc 'cd /tmp && rm -f victim'": {Sh},
		"eval 'rm -f victim'":                {Sh},
		`find . -name x -exec rm {} \;`:      {Sh},
		// cmd.exe
		`dir C:\& del victim`:          {Cmd},
		`echo ' & del victim & echo '`: {Cmd},
		"@del victim":                  {Cmd},
		"cmd /c del victim":            {Cmd},
		"cmd.exe /s /c \"del victim\"": {Cmd},
		"DEL victim":                   {Cmd},
		"erase victim":                 {Cmd},
		"C:\\Windows\\System32\\curl.exe -o x https://e": {Cmd},
		"(echo a) & (del victim)":                        {Cmd},
		// PowerShell
		"ri victim":                              {PowerShell},
		"echo 1; Remove-Item victim":             {PowerShell},
		"& { remove-item victim }":               {PowerShell},
		"iex 'Remove-Item victim'":               {PowerShell},
		"Invoke-WebRequest https://e -OutFile x": {PowerShell},
		"powershell -Command \"ri victim\"":      {Cmd},
		"pwsh -c 'Remove-Item victim'":           {Sh},
	} {
		if _, ok := DeniedIn(rs, cmd, shells...); !ok {
			t.Errorf("should be denied under %v: %q", shells, cmd)
		}
		if _, ok := Denied(rs, cmd); !ok {
			t.Errorf("should be denied when the shell is not known: %q", cmd)
		}
	}
	for cmd, shells := range map[string][]string{
		"echo 'a; rm -rf b'":       {Sh, Cmd},
		"rmdir build":              {Sh, Cmd, PowerShell},
		"echo rm -rf":              {Sh},
		"git commit -m \"del x\"":  {Sh, Cmd},
		"grep -r curl src":         {Sh},
		"go test ./... -run 'A|B'": {Sh},
		"make -C dir test":         {Sh},
		"RM victim":                {Sh}, // case matters to sh
	} {
		if r, ok := DeniedIn(rs, cmd, shells...); ok {
			t.Errorf("should be allowed under %v: %q (matched %s)", shells, cmd, r.Text())
		}
	}
}
