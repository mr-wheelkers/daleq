package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/claudeperm"
)

const allowSubmit = `{"permissions":{"allow":["Bash(daleq submit:*)"]}}`

// claude sets up Claude Code's settings for one test: the user's settings.json with the given content ("" = none),
// an empty project and no managed policy. It returns the project directory, which is also the working directory.
func claude(t *testing.T, userSettings string) string {
	t.Helper()
	t.Setenv("DALEQ_HOOK", "")
	user, project := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	t.Setenv("CLAUDE_PROJECT_DIR", project)
	oldManaged, oldWindows := claudeperm.ManagedSettings, onWindows
	claudeperm.ManagedSettings = []string{filepath.Join(t.TempDir(), "managed-settings.json")}
	onWindows = false
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(project); err != nil { // so that no settings file above the repository is read
		t.Fatal(err)
	}
	t.Cleanup(func() {
		claudeperm.ManagedSettings, onWindows = oldManaged, oldWindows
		os.Chdir(wd)
	})
	if userSettings != "" {
		writeFile(t, filepath.Join(user, "settings.json"), userSettings)
	}
	return project
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// call runs the hook on a tool call. fields are added to tool_input; top to the input itself.
func call(t *testing.T, tool, cmd string, fields, top map[string]any) (code int, stdout, stderr string) {
	t.Helper()
	ti := map[string]any{"command": cmd, "description": "what it does"}
	for k, v := range fields {
		ti[k] = v
	}
	in := map[string]any{"session_id": "s", "hook_event_name": "PreToolUse", "permission_mode": "default",
		"tool_name": tool, "tool_input": ti}
	if wd, err := os.Getwd(); err == nil {
		in["cwd"] = wd
	}
	for k, v := range top {
		in[k] = v
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code = PreToolUse(bytes.NewReader(data), &out, &errb)
	return code, out.String(), errb.String()
}

type hookOutput struct {
	H struct {
		Event   string         `json:"hookEventName"`
		Dec     string         `json:"permissionDecision"`
		Reason  string         `json:"permissionDecisionReason"`
		Input   map[string]any `json:"updatedInput"`
		Context string         `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// outcome is what the hook did with a call: "pass", "deny", or a rewrite with the command it put in: "rewrite"
// when Claude Code is to run it unasked, "ask" when it is to ask the user first.
func outcome(t *testing.T, code int, stdout, stderr string) (what, command string, out hookOutput) {
	t.Helper()
	switch {
	case code == 2:
		if stdout != "" || !strings.Contains(stderr, "Blocked by the daleq hook") {
			t.Errorf("a deny prints its reason on stderr and nothing on stdout: %q %q", stdout, stderr)
		}
		return "deny", "", out
	case code == 0 && stdout == "":
		if stderr != "" {
			t.Errorf("a pass prints nothing: %q", stderr)
		}
		return "pass", "", out
	case code == 0:
		// stdout must be one JSON object and nothing else, or Claude Code takes it for plain text.
		dec := json.NewDecoder(strings.NewReader(stdout))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&out); err != nil {
			t.Fatalf("stdout is not the hook's JSON: %v\n%s", err, stdout)
		}
		if rest, _ := dec.Token(); rest != nil || stderr != "" {
			t.Errorf("more than the JSON was printed: %q %q", stdout, stderr)
		}
		if out.H.Event != "PreToolUse" || (out.H.Dec != "allow" && out.H.Dec != "ask") || out.H.Reason == "" {
			t.Errorf("decision: %+v", out.H)
		}
		command, _ = out.H.Input["command"].(string)
		if !strings.HasPrefix(command, "daleq submit ") || out.H.Context == "" {
			t.Errorf("a rewrite puts in a daleq submit and tells the agent: %+v", out.H)
		}
		return map[string]string{"allow": "rewrite", "ask": "ask"}[out.H.Dec], command, out
	}
	t.Fatalf("exit %d", code)
	return
}

const (
	serverFlags = `daleq submit --kind io --here --ready-on '` + serverReady + `' --until-ready --max-wait 110 -- `
	pythonFlags = `daleq submit --kind io --here --ready-on '` + serverReady + `' --env PYTHONUNBUFFERED=1 --until-ready --max-wait 110 -- `
	watchFlags  = `daleq submit --kind io --here --ready-on '` + watchReady + `' --until-ready --max-wait 110 -- `
)

func TestRewriteDenyOrPass(t *testing.T) {
	claude(t, allowSubmit)
	for _, c := range []struct {
		cmd  string
		want string // the rewritten command, "deny" or "pass"
	}{
		// Dev servers that are the whole command line.
		{"npm run dev", serverFlags + "npm run dev"},
		{"npm start", serverFlags + "npm start"},
		{"pnpm dev", serverFlags + "pnpm dev"},
		{"yarn dev", serverFlags + "yarn dev"},
		{"bun run dev", serverFlags + "bun run dev"},
		{"npm run dev:server", serverFlags + "npm run dev:server"},
		{"npm run preview", serverFlags + "npm run preview"},
		{"npm run dev -- --port 3000", serverFlags + "npm run dev -- --port 3000"},
		{"  npm   run dev  ", serverFlags + "npm run dev"},
		{"vite", serverFlags + "vite"},
		{"vite --port 3000", serverFlags + "vite --port 3000"},
		{"npx vite preview", serverFlags + "npx vite preview"},
		{"next dev -p 3001", serverFlags + "next dev -p 3001"},
		{"npx next dev", serverFlags + "npx next dev"},
		{"astro dev", serverFlags + "astro dev"},
		{"npx ng serve --port 4200", serverFlags + "npx ng serve --port 4200"},
		{"npx -y serve dist", serverFlags + "npx -y serve dist"},
		{"http-server .", serverFlags + "http-server ."},
		{"python3 -m http.server 8000", pythonFlags + "python3 -m http.server 8000"},
		{"python manage.py runserver", pythonFlags + "python manage.py runserver"},
		{"./manage.py runserver 0.0.0.0:8000", pythonFlags + "./manage.py runserver 0.0.0.0:8000"},
		{"uvicorn app.main:app --reload", pythonFlags + "uvicorn app.main:app --reload"},
		{"python -m uvicorn app:app", pythonFlags + "python -m uvicorn app:app"},
		{"flask run", pythonFlags + "flask run"},
		{"flask --app hello run", pythonFlags + "flask --app hello run"},
		{"php -S localhost:8000", serverFlags + "php -S localhost:8000"},
		{"php artisan serve", serverFlags + "php artisan serve"},
		{"hugo server", serverFlags + "hugo server"},
		{"mkdocs serve", serverFlags + "mkdocs serve"},
		// Watchers with a known line that ends their first pass.
		{"tsc -w", watchFlags + "tsc -w"},
		{"tsc --watch", watchFlags + "tsc --watch"},
		{"npx tsc -w -p .", watchFlags + "npx tsc -w -p ."},
		{"vitest --watch", watchFlags + "vitest --watch"},
		// Quotes that change nothing are dropped: the words are the same.
		{`npm run dev -- --host "0.0.0.0"`, serverFlags + "npm run dev -- --host 0.0.0.0"},
		{`npm "run" dev`, serverFlags + "npm run dev"},
		{`npm r'u'n dev "--port" 30"00"`, serverFlags + "npm run dev --port 3000"},
		{`uvicorn "app.main:app" --port '8000'`, pythonFlags + "uvicorn app.main:app --port 8000"},
		// Arguments that look like daleq's own flags stay the command's: they come after the --.
		{"npm run dev --shell cmd --ready-on x -- --kind cpu", serverFlags + "npm run dev --shell cmd --ready-on x -- --kind cpu"},
		{"npm run dev -- --", serverFlags + "npm run dev -- --"},

		// Waiting, polling and following: nothing to run as a server.
		{"sleep 600", "deny"},
		{"while true; do sleep 5; done", "deny"},
		{"until curl -sf localhost:8080; do sleep 1; done", "deny"},
		{"for i in 1 2 3; do curl -sf x && break; sleep 5; done", "deny"},
		{"tail -f build.log", "deny"},
		{"docker compose logs -f", "deny"},
		{"watch -n 1 ls", "deny"},
		// More than one command, or one that is not the whole line.
		{"cd web && npm run dev", "deny"},
		{"npm run build && npm run dev", "deny"},
		{"npm run dev; ls", "deny"},
		{"npm run dev &", "deny"},
		{"npm run dev & sleep 5; curl localhost:3000", "deny"},
		{"(npm run dev)", "deny"},
		{"{ npm run dev; }", "deny"},
		{"npm run dev\nnpm test", "deny"},
		{"npm run dev || true", "deny"},
		// Pipelines and redirects.
		{"npm run dev | tee dev.log", "deny"},
		{"npm run dev > dev.log 2>&1", "deny"},
		{"npm run dev 2>&1", "deny"},
		{"npm run dev < /dev/null", "deny"},
		{"npm run dev >/dev/null &", "deny"},
		// Wrappers and environment: the job would not run in the same setting.
		{"PORT=3000 npm run dev", "deny"},
		{"env PORT=3 npm run dev", "deny"},
		{"nohup npm run dev", "deny"},
		{"sudo -E npm run dev", "deny"},
		{"exec npm run dev", "deny"},
		{"time npm run dev", "deny"},
		{"bash -c 'npm run dev'", "deny"},
		{"timeout 600 npm run dev", "deny"},
		{"pnpm --filter web dev", "deny"},
		{"npm --prefix web run dev", "deny"},
		// Expansions: the daemon's shell would not expand them as this one does.
		{"npm run dev -- --port $PORT", "deny"},
		{`npm run dev -- --port "$PORT"`, "deny"},
		{`npm run dev -- --name "$(id)"`, "deny"},
		{"npm run dev -- `id`", "deny"},
		{`npm run dev -- "` + "`id`" + `"`, "deny"},
		{"npm run dev -- ~/site", "deny"},
		{"npm run dev -- *.js", "deny"},
		{"npm run dev -- a?", "deny"},
		{"npm run dev -- [ab]", "deny"},
		{"npm run dev -- {a,b}", "deny"},
		{"vite --port=$((3000+1))", "deny"},
		{"npm run dev -- !!", "deny"},
		{"npm run dev -- =ls", "deny"},
		{"npm run dev -- '=ls'", "deny"},
		{"npm run dev -- <(echo x)", "deny"},
		// Hostile or merely unusual quoting: anything that would need quotes in the rewritten line.
		{"npm run dev -- '$(echo INJECTED)'", "deny"},
		{"npm run dev -- 'a b'", "deny"},
		{`npm run dev -- "a;b"`, "deny"},
		{"npm run dev -- 'x' ; echo INJECTED", "deny"},
		{"npm run dev -- 'x'; echo INJECTED; echo 'y'", "deny"},
		{`npm run dev -- 'it'\''s'`, "deny"},
		{`npm run dev -- "x\"; echo INJECTED; \""`, "deny"},
		{`npm run dev -- "x\\"`, "deny"},
		{"npm run dev -- ''", "deny"},
		{`npm run dev -- ""`, "deny"},
		{"npm run dev -- 'never closed", "deny"},
		{`npm run dev -- "never closed`, "deny"},
		{"npm run dev -- 'a\nb'", "deny"},
		{"npm run dev -- \"a\nb\"", "deny"},
		{"npm run dev\r", "deny"},
		{"npm run dev\t--port 1", "deny"},
		{"npm run dev -- a\\ b", "deny"},
		{"npm run dev -- \\;", "deny"},
		{"npm run dev -- $'a\\nb'", "deny"},
		{"npm run dev -- 'a\x00b'", "deny"},
		{"npm run dev -- 'a\x1b[2Jb'", "deny"},
		{"npm run dev -- @file", "deny"},
		{"npm run dev -- x#y", "deny"},
		{"npm run dev -- é", "deny"},
		{"npm run dev -- x", "deny"},
		{"npm run dev -- a’b", "deny"},
		{`npm "run" dev "; echo INJECTED"`, "deny"},
		{"npm run dev -- '--ready-on=.*' '-- rm -rf x'", "deny"},
		// Servers and watchers without a known ready line.
		{"npm run watch", "deny"},
		{"jest --watchAll", "deny"},
		{"cargo watch -x test", "deny"},
		{"rails s", "deny"},
		{"nodemon app.js", "deny"},
		{"docker compose up", "deny"},
		{"kubectl port-forward svc/web 8080:80", "deny"},
		{"gh run watch 123", "deny"},

		// What the hook never touched.
		{"ls", "pass"},
		{"npm run build", "pass"},
		{"vite build", "pass"},
		{"npm run dev --help", "pass"},
		{"npx serve --help", "pass"},
		{"echo 'npm run dev'", "pass"},
		{"timeout 30s npm run dev", "pass"},
		{"daleq submit --wait -- npm run dev", "pass"},
		{"npm run dev # daleq:allow", "pass"},
		{"npm run dev > dev.log 2>&1 & # daleq:allow", "pass"},
		// A quoted program or script name is text to the hook, as before: it never saw these as servers.
		{"'npm run dev'", "pass"},
		{"npm 'run dev'", "pass"},
		{`'npm' run dev`, "pass"},
	} {
		code, stdout, stderr := call(t, "Bash", c.cmd, nil, nil)
		what, command, _ := outcome(t, code, stdout, stderr)
		if c.want == "deny" || c.want == "pass" {
			if what != c.want {
				t.Errorf("%q: %s %s, want %s", c.cmd, what, command, c.want)
			}
			continue
		}
		if what != "rewrite" || command != c.want {
			t.Errorf("%q: %s %s\nwant rewrite %s", c.cmd, what, command, c.want)
		}
	}
}

// A rewrite sent as "allow" skips Claude Code's prompt. So it is sent that way only when Claude Code would not
// have asked about the daleq submit anyway; otherwise it is sent as "ask", and the user decides on the rewritten
// command: the hook never approves what the user did not.
func TestRewriteAsksUnlessDaleqSubmitIsAlreadyAllowed(t *testing.T) {
	for _, c := range []struct {
		name          string
		user, project string // settings.json of the user; settings.local.json of the project
		parent        string // settings.json in the directory above the project
		managed       string
		mode          string
		want          string // "rewrite" (allow), "ask" or "deny"
	}{
		{name: "nothing allowed", want: "ask"},
		{name: "prefix rule", user: allowSubmit, want: "rewrite"},
		{name: "all of daleq", user: `{"permissions":{"allow":["Read","Bash(daleq:*)"]}}`, want: "rewrite"},
		{name: "glob", user: `{"permissions":{"allow":["Bash(daleq submit *)"]}}`, want: "rewrite"},
		{name: "glob on daleq", user: `{"permissions":{"allow":["Bash(daleq *)"]}}`, want: "rewrite"},
		{name: "every Bash command", user: `{"permissions":{"allow":["Bash"]}}`, want: "rewrite"},
		{name: "project rule, as Claude Code saves it", project: allowSubmit, want: "rewrite"},
		{name: "managed rule", managed: allowSubmit, want: "rewrite"},
		{name: "bypassPermissions", mode: "bypassPermissions", want: "rewrite"},
		{name: "another daleq command", user: `{"permissions":{"allow":["Bash(daleq status:*)","Bash(daleq logs:*)"]}}`, want: "ask"},
		{name: "another submit", user: `{"permissions":{"allow":["Bash(daleq submit --wait:*)"]}}`, want: "ask"},
		{name: "the dev server itself", user: `{"permissions":{"allow":["Bash(npm run dev)","Bash(npm:*)"]}}`, want: "ask"},
		{name: "the MCP tool", user: `{"permissions":{"allow":["mcp__daleq__daleq_submit"]}}`, want: "ask"},
		{name: "a look-alike", user: `{"permissions":{"allow":["Bash(daleqx:*)","Bash(daleq submitted:*)"]}}`, want: "ask"},
		{name: "a rule above the project", parent: allowSubmit, want: "ask"},
		{name: "acceptEdits", mode: "acceptEdits", want: "ask"},
		{name: "auto", mode: "auto", want: "ask"},
		{name: "plan", mode: "plan", want: "ask"},
		{name: "no mode", mode: "-", want: "ask"},
		{name: "managed rules only", user: allowSubmit, project: allowSubmit, managed: `{"allowManagedPermissionRulesOnly":true}`, want: "ask"},
		{name: "managed rules only, and one of them", managed: `{"allowManagedPermissionRulesOnly":true,"permissions":{"allow":["Bash(daleq submit:*)"]}}`, want: "rewrite"},
		// Allow rules that cannot be read grant nothing; asking is still safe.
		{name: "allow is not a list", user: `{"permissions":{"allow":"Bash(daleq submit:*)"}}`, want: "ask"},
		// Nobody can be asked in dontAsk mode, so the command is turned away with the usual message.
		{name: "dontAsk", mode: "dontAsk", want: "deny"},
		{name: "dontAsk, allowed", user: allowSubmit, mode: "dontAsk", want: "rewrite"},
		// A settings file that cannot be parsed may hold a deny rule: no rewrite at all.
		{name: "broken user settings", user: `{"permissions":{"allow":["Bash(daleq submit:*)"]`, want: "deny"},
		{name: "broken project settings", user: allowSubmit, project: `{`, want: "deny"},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			claude(t, c.user)
			project := filepath.Join(base, "work", "app")
			writeFile(t, filepath.Join(project, "README"), "")
			t.Setenv("CLAUDE_PROJECT_DIR", project)
			if err := os.Chdir(project); err != nil {
				t.Fatal(err)
			}
			if c.project != "" {
				writeFile(t, filepath.Join(project, ".claude", "settings.local.json"), c.project)
			}
			if c.parent != "" {
				writeFile(t, filepath.Join(base, "work", ".claude", "settings.json"), c.parent)
			}
			if c.managed != "" {
				writeFile(t, claudeperm.ManagedSettings[0], c.managed)
			}
			top := map[string]any{}
			if c.mode == "-" {
				top["permission_mode"] = nil
			} else if c.mode != "" {
				top["permission_mode"] = c.mode
			}
			code, stdout, stderr := call(t, "Bash", "npm run dev", nil, top)
			what, command, out := outcome(t, code, stdout, stderr)
			if what != c.want {
				t.Fatalf("%s %s, want %s", what, command, c.want)
			}
			if what == "deny" {
				return
			}
			// Asked or not, it is the same rewritten command, and the same note for the agent.
			if command != serverFlags+"npm run dev" || !strings.Contains(out.H.Context, "daleq cancel ID") {
				t.Errorf("%s: %s\n%s", what, command, out.H.Context)
			}
			if what == "ask" {
				// The reason is what the user reads in the prompt: that daleq rewrote the command, and from what.
				for _, s := range []string{"daleq hook rewrote", "`npm run dev`", "daleq job", "Bash(daleq submit:*)", "DALEQ_HOOK=deny"} {
					if !strings.Contains(out.H.Reason, s) {
						t.Errorf("the reason should mention %q: %s", s, out.H.Reason)
					}
				}
			}
		})
	}
}

// Whether Claude Code asks or not changes nothing else: what is not rewritten when a daleq submit is allowed is
// not rewritten when it is not, and deny and ask rules, modes and the escape hold the same.
func TestRewriteAskedKeepsTheSameLimits(t *testing.T) {
	claude(t, "")
	bg := map[string]any{"run_in_background": true}
	for _, c := range []struct {
		mode, tool, cmd string
		fields          map[string]any
		want            string
	}{
		{"", "Bash", "npm run dev", nil, "ask"},
		{"", "Bash", "python3 -m http.server 8000", bg, "ask"},
		{"strict", "Bash", "tsc --watch", bg, "ask"},
		{"", "Bash", "cd web && npm run dev", nil, "deny"},
		{"", "Bash", "npm run dev > dev.log 2>&1 &", nil, "deny"},
		{"", "Bash", "PORT=3000 npm run dev", nil, "deny"},
		{"", "Bash", "npm run dev -- '$(echo INJECTED)'", nil, "deny"},
		{"", "Bash", "npm run dev -- 'x'; echo INJECTED", nil, "deny"},
		{"", "Bash", "sleep 600", nil, "deny"},
		{"", "Bash", "tail -f build.log", nil, "deny"},
		{"", "Bash", "while true; do sleep 5; done", nil, "deny"},
		{"", "PowerShell", "npm run dev", nil, "deny"},
		{"deny", "Bash", "npm run dev", nil, "deny"},
		{"strict,deny", "Bash", "npm run dev", bg, "deny"},
		{"strict", "Bash", "go build ./...", bg, "deny"},
		{"off", "Bash", "npm run dev", nil, "pass"},
		{"", "Bash", "npm run dev # daleq:allow", nil, "pass"},
		{"", "Bash", "npm run build", nil, "pass"},
	} {
		t.Setenv("DALEQ_HOOK", c.mode)
		code, stdout, stderr := call(t, c.tool, c.cmd, c.fields, nil)
		what, command, out := outcome(t, code, stdout, stderr)
		if what != c.want {
			t.Errorf("DALEQ_HOOK=%q %s %q: %s %s, want %s", c.mode, c.tool, c.cmd, what, command, c.want)
		}
		if _, bgKept := out.H.Input["run_in_background"]; what == "ask" && (bgKept || out.H.Input["description"] != "what it does") {
			t.Errorf("%q: updatedInput = %v", c.cmd, out.H.Input)
		}
	}
	// A deny or ask rule on the command itself: turned away, not asked about in its rewritten form.
	for _, user := range []string{`{"permissions":{"deny":["Bash(npm run:*)"]}}`, `{"permissions":{"ask":["Bash(npm:*)"]}}`} {
		claude(t, user)
		code, stdout, stderr := call(t, "Bash", "npm run dev", nil, nil)
		if what, command, _ := outcome(t, code, stdout, stderr); what != "deny" {
			t.Errorf("%s: %s %s, want deny", user, what, command)
		}
	}
}

// A command Claude Code's own rules refuse, or ask about, is never rewritten into one that passes, whatever is
// allowed otherwise.
func TestRewriteNeverStepsAroundDenyOrAskRules(t *testing.T) {
	for _, c := range []struct {
		name, cmd    string
		user         string
		project, sub string // settings.json of the project; of the directory the command runs in
		mode         string
	}{
		{name: "exact", cmd: "npm run dev", user: `{"permissions":{"allow":["Bash(daleq:*)"],"deny":["Bash(npm run dev)"]}}`},
		{name: "prefix", cmd: "npm run dev -- --port 1", user: `{"permissions":{"allow":["Bash"],"deny":["Bash(npm run:*)"]}}`},
		{name: "glob", cmd: "python3 -m http.server 8000", user: `{"permissions":{"allow":["Bash"],"deny":["Bash(python3 *)"]}}`},
		{name: "all of Bash", cmd: "vite", user: `{"permissions":{"allow":["Bash(daleq:*)"],"deny":["Bash"]}}`},
		{name: "bypassPermissions", cmd: "npm run dev", user: `{"permissions":{"deny":["Bash(npm:*)"]}}`, mode: "bypassPermissions"},
		{name: "hidden by quotes", cmd: `npm run dev "--host" 0.0.0.0`, user: `{"permissions":{"allow":["Bash(daleq:*)"],"deny":["Bash(npm run dev --host:*)"]}}`},
		{name: "project rule", cmd: "npm run dev", user: allowSubmit, project: `{"permissions":{"deny":["Bash(npm run dev:*)"]}}`},
		{name: "rule where it runs", cmd: "npm run dev", user: allowSubmit, sub: `{"permissions":{"deny":["Bash(npm run dev:*)"]}}`},
		{name: "ask rule", cmd: "npm run dev", user: `{"permissions":{"allow":["Bash(daleq:*)"],"ask":["Bash(npm run:*)"]}}`},
		{name: "ask rule, bypassPermissions", cmd: "npm start", user: `{"permissions":{"ask":["Bash(npm:*)"]}}`, mode: "bypassPermissions"},
		{name: "broken settings where it runs", cmd: "npm run dev", user: allowSubmit, sub: `{"permissions":`},
		{name: "ask is not a list", cmd: "npm run dev", user: `{"permissions":{"allow":["Bash(daleq:*)"],"ask":{}}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			project := claude(t, c.user)
			sub := filepath.Join(project, "web")
			writeFile(t, filepath.Join(sub, "package.json"), "{}")
			if c.project != "" {
				writeFile(t, filepath.Join(project, ".claude", "settings.json"), c.project)
			}
			if c.sub != "" {
				writeFile(t, filepath.Join(sub, ".claude", "settings.json"), c.sub)
			}
			top := map[string]any{"cwd": sub} // the agent ran cd web earlier
			if c.mode != "" {
				top["permission_mode"] = c.mode
			}
			code, stdout, stderr := call(t, "Bash", c.cmd, nil, top)
			if what, command, _ := outcome(t, code, stdout, stderr); what != "deny" {
				t.Errorf("%s %s, want deny", what, command)
			}
		})
	}
}

func TestRewriteModes(t *testing.T) {
	claude(t, allowSubmit)
	bg := map[string]any{"run_in_background": true}
	for _, c := range []struct {
		mode, tool, cmd string
		fields          map[string]any
		windows         bool
		want            string
	}{
		{"", "Bash", "npm run dev", nil, false, "rewrite"},
		{"deny", "Bash", "npm run dev", nil, false, "deny"},
		{"strict,deny", "Bash", "npm run dev", nil, false, "deny"},
		{"deny, strict", "Bash", "go build ./...", bg, false, "deny"},
		{"off", "Bash", "npm run dev", nil, false, "pass"},
		{"", "Bash", "npm run dev # daleq:allow", nil, false, "pass"},
		// Background runs: a server is rewritten like any other; strict still turns the rest away.
		{"", "Bash", "npm run dev", bg, false, "rewrite"},
		{"strict", "Bash", "npm run dev", bg, false, "rewrite"},
		{"strict", "Bash", "go build ./...", bg, false, "deny"},
		{"strict", "Bash", "npm run dev --help", bg, false, "deny"},
		{"", "Bash", "go build ./...", bg, false, "pass"},
		// PowerShell, and Bash on Windows (where a job runs under cmd.exe), keep the deny.
		{"", "PowerShell", "npm run dev", nil, false, "deny"},
		{"", "PowerShell", "vite", bg, false, "deny"},
		{"", "Bash", "npm run dev", nil, true, "deny"},
	} {
		t.Setenv("DALEQ_HOOK", c.mode)
		onWindows = c.windows
		code, stdout, stderr := call(t, c.tool, c.cmd, c.fields, nil)
		if what, command, _ := outcome(t, code, stdout, stderr); what != c.want {
			t.Errorf("DALEQ_HOOK=%q %s %q (windows %v): %s %s, want %s", c.mode, c.tool, c.cmd, c.windows, what, command, c.want)
		}
	}
}

// updatedInput replaces the whole tool input, so the fields the hook does not change must come back as they were.
func TestRewriteKeepsTheRestOfTheInput(t *testing.T) {
	claude(t, allowSubmit)
	for _, c := range []struct {
		timeout any // tool_input.timeout in ms, nil = none
		maxWait string
	}{{nil, "110"}, {120000, "110"}, {600000, "540"}, {60000, "50"}, {5000, "10"}, {"soon", "110"}} {
		fields := map[string]any{"run_in_background": true, "future_field": map[string]any{"a": []any{1.0, "b"}}}
		if c.timeout != nil {
			fields["timeout"] = c.timeout
		}
		code, stdout, stderr := call(t, "Bash", "npm run dev", fields, nil)
		what, command, out := outcome(t, code, stdout, stderr)
		if what != "rewrite" || !strings.Contains(command, " --until-ready --max-wait "+c.maxWait+" -- npm run dev") {
			t.Fatalf("timeout %v: %s %s", c.timeout, what, command)
		}
		want := map[string]any{"command": command, "description": "what it does", "future_field": fields["future_field"]}
		if c.timeout != nil {
			want["timeout"] = c.timeout
		}
		got, _ := json.Marshal(out.H.Input)
		wantJSON, _ := json.Marshal(want)
		var g, w any
		json.Unmarshal(got, &g)
		json.Unmarshal(wantJSON, &w)
		gs, _ := json.Marshal(g)
		ws, _ := json.Marshal(w)
		if string(gs) != string(ws) {
			t.Errorf("timeout %v: updatedInput = %s, want %s (run_in_background dropped, the rest kept)", c.timeout, gs, ws)
		}
	}
}

// The agent has to learn that its command became a job, and how to follow and stop it.
func TestRewriteTellsTheAgent(t *testing.T) {
	claude(t, allowSubmit)
	code, stdout, stderr := call(t, "Bash", "npm run dev", nil, nil)
	what, command, out := outcome(t, code, stdout, stderr)
	if what != "rewrite" {
		t.Fatal(what)
	}
	for _, s := range []string{"the command starts a dev server", "daleq job", "`" + command + "`", "id", "daleq logs ID",
		"daleq wait ID --until-ready", "daleq cancel ID", "Exit 6", "110 s", "# daleq:allow"} {
		if !strings.Contains(out.H.Context, s) {
			t.Errorf("additionalContext should mention %q: %s", s, out.H.Context)
		}
	}
	// A byte order mark in front of the input changes nothing.
	var o, e bytes.Buffer
	in := "\xef\xbb\xbf" + `{"tool_name":"Bash","permission_mode":"bypassPermissions","tool_input":{"command":"vite"}}`
	if code := PreToolUse(strings.NewReader(in), &o, &e); code != 0 || !strings.Contains(o.String(), `-- vite"`) {
		t.Errorf("with a BOM: %d %q %q", code, o.String(), e.String())
	}
}

func TestShWords(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		want []string // nil = refused
	}{
		{"npm run dev", []string{"npm", "run", "dev"}},
		{" a  b ", []string{"a", "b"}},
		{`a 'b c' "d e" f'g'"h"`, []string{"a", "b c", "d e", "fgh"}},
		{`a '' ""`, []string{"a", "", ""}},
		{`a '$(x) "y" \ ;|&'`, []string{"a", `$(x) "y" \ ;|&`}},
		{`a "it's; x | y"`, []string{"a", "it's; x | y"}},
		{"a @b %c +d =e :f ,g .h /i -j _k", []string{"a", "@b", "%c", "+d", "=e", ":f", ",g", ".h", "/i", "-j", "_k"}},
		{"", nil}, {"   ", nil},
		{`a "$x"`, nil}, {`a "\x"`, nil}, {"a \"`x`\"", nil}, {`a \b`, nil},
		{"a;b", nil}, {"a|b", nil}, {"a&", nil}, {"a>b", nil}, {"a<b", nil}, {"(a)", nil}, {"a $b", nil}, {"a `b`", nil},
		{"a #b", nil}, {"a ~", nil}, {"a *", nil}, {"a ?", nil}, {"a [b]", nil}, {"a {b}", nil}, {"a !b", nil}, {"a ^b", nil},
		{"a\nb", nil}, {"a\tb", nil}, {"a 'b\nc'", nil}, {"a 'b", nil}, {`a "b`, nil}, {"a é", nil},
	} {
		got, ok := shWords(c.cmd)
		if ok != (c.want != nil) || strings.Join(got, "\x00") != strings.Join(c.want, "\x00") {
			t.Errorf("shWords(%q) = %q, %v; want %q", c.cmd, got, ok, c.want)
		}
	}
}

func regexpFor(t *testing.T, re string) *regexp.Regexp {
	t.Helper()
	r, err := regexp.Compile(re) // as the daemon compiles --ready-on
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Every family's ready pattern is a regexp daleq accepts, and matches what the tool prints when it is up.
func TestReadyPatterns(t *testing.T) {
	for _, line := range []string{
		"  VITE v5.4.2  ready in 312 ms",
		"  ➜  Local:   http://localhost:5173/",
		"   - Local:        http://localhost:3000",
		" ✓ Ready in 2.1s",
		"Serving HTTP on 0.0.0.0 port 8000 (http://0.0.0.0:8000/) ...",
		"Serving HTTP on :: port 8000 (http://[::]:8000/) ...",
		"Starting development server at http://127.0.0.1:8000/",
		"INFO:     Uvicorn running on http://127.0.0.1:8000 (Press CTRL+C to quit)",
		" * Running on http://127.0.0.1:5000",
		"[Thu Nov 19 10:00:00 2026] PHP 8.3.1 Development Server (http://localhost:8000) started",
		"Web Server is available at http://localhost:1313/ (bind address 127.0.0.1)",
		"INFO    -  [10:00:00] Serving on http://127.0.0.1:8000/",
		"Example app listening on port 3000",
		"webpack 5.90.0 compiled successfully in 1200 ms",
	} {
		if !regexpFor(t, serverReady).MatchString(line) {
			t.Errorf("serverReady does not match %q", line)
		}
	}
	for _, line := range []string{"> app@1.0.0 dev", "> vite", "Compiling...", "Watching for file changes with StatReloader",
		"Performing system checks...", "INFO:     Started reloader process [123] using WatchFiles", "connecting to db:5432"} {
		if regexpFor(t, serverReady).MatchString(line) {
			t.Errorf("serverReady matches %q, which comes before the server is up", line)
		}
	}
	for _, line := range []string{"[10:00:00 AM] Found 0 errors. Watching for file changes.", " PASS  Waiting for file changes..."} {
		if !regexpFor(t, watchReady).MatchString(line) {
			t.Errorf("watchReady does not match %q", line)
		}
	}
}

// TestRewrittenLineMeansTheSameToAShell runs the original command and the rewritten one through each shell
// installed here, with stand-ins for daleq and the programs that print their arguments: the job's words must be
// the ones the shell gave the program, and daleq's own flags the ones meant.
func TestRewrittenLineMeansTheSameToAShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook does not rewrite on Windows, and the stand-ins are sh scripts")
	}
	claude(t, allowSubmit)
	bin := t.TempDir()
	for _, prog := range []string{"daleq", "npm", "uvicorn", "python3", "vite", "tsc"} {
		writeFile(t, filepath.Join(bin, prog), "#!/bin/sh\nprintf '%s\\n' \"${0##*/}\" \"$@\"\n")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(shell, line string) []string {
		out, err := exec.Command(shell, "-c", line).CombinedOutput()
		if err != nil {
			t.Fatalf("%s -c %q: %v\n%s", shell, line, err, out)
		}
		return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	}
	ran := 0
	for _, shell := range []string{"sh", "bash", "zsh", "dash"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Logf("%s: not installed, skipped", shell)
			continue
		}
		ran++
		for _, c := range []struct {
			cmd   string
			flags []string
		}{
			{"npm run dev", []string{"--kind", "io", "--here", "--ready-on", serverReady, "--until-ready", "--max-wait", "110"}},
			{`npm run dev -- --host "0.0.0.0" '--port=3000' a,b %c x:y`, []string{"--kind", "io", "--here", "--ready-on", serverReady, "--until-ready", "--max-wait", "110"}},
			{`npm "run" dev --ready-on x -- --kind cpu`, []string{"--kind", "io", "--here", "--ready-on", serverReady, "--until-ready", "--max-wait", "110"}},
			{`uvicorn "app.main:app" --reload`, []string{"--kind", "io", "--here", "--ready-on", serverReady, "--env", "PYTHONUNBUFFERED=1", "--until-ready", "--max-wait", "110"}},
			{"python3 -m http.server 8000", []string{"--kind", "io", "--here", "--ready-on", serverReady, "--env", "PYTHONUNBUFFERED=1", "--until-ready", "--max-wait", "110"}},
			{"vite --port 3000", []string{"--kind", "io", "--here", "--ready-on", serverReady, "--until-ready", "--max-wait", "110"}},
			{"tsc -w -p .", []string{"--kind", "io", "--here", "--ready-on", watchReady, "--until-ready", "--max-wait", "110"}},
		} {
			code, stdout, stderr := call(t, "Bash", c.cmd, nil, nil)
			what, command, _ := outcome(t, code, stdout, stderr)
			if what != "rewrite" {
				t.Fatalf("%q: %s", c.cmd, what)
			}
			direct := run(shell, c.cmd)
			want := append(append([]string{"daleq", "submit"}, c.flags...), "--")
			want = append(want, direct...)
			if got := run(shell, command); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
				t.Errorf("%s: %q became %q,\nwhich runs  %q,\nwant        %q", shell, c.cmd, command, got, want)
			}
		}
	}
	if ran == 0 {
		t.Skip("no shell to run the lines with")
	}
}
