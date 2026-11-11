package hook

import (
	"bytes"
	"strings"
	"testing"
)

// claudeCommit is how Claude Code writes a commit message: a heredoc inside a command substitution.
const claudeCommit = `git commit -m "$(cat <<'EOF'
Retry until the port is free instead of sleep 5

Don't block on npm run dev; mention the --watch flag. while true; do sleep 1; done
EOF
)"`

func TestCheckBash(t *testing.T) {
	blocked := []string{
		// Polling loops.
		"while ! curl -s localhost:3000; do sleep 2; done",
		"until [ -f done ]; do sleep 5; done",
		"until curl -sf localhost:8080; do sleep 1; done",
		"for i in 1 2 3; do echo; done; while true; do sleep 5; done",
		"for i in $(seq 1 60); do curl -sf localhost:3000 && break; sleep 5; done",
		"for i in {1..30}; do\n  if curl -s x; then break; fi\n  sleep 2\ndone",
		"while sleep 5; do curl -s x; done",
		"while true; do date; done",
		"while :; do ls; done",
		// Shell bodies.
		"bash -c 'while true; do curl x; sleep 1; done'",
		`sh -c "until curl -s x; do sleep 1; done"`,
		"timeout 300 bash -c 'until curl -sf localhost:3000; do sleep 2; done'",
		"bash -lc 'npm run dev'",
		"bash <<'EOF'\nwhile true; do sleep 1; done\nEOF",
		"ssh host true; bash -c \"sh -c 'tail -f x.log'\"",
		// Sleeps.
		"sleep 600 && echo later",
		"sleep 5m",
		"sleep 1h; ls",
		"sleep infinity",
		"timeout 120 sleep 90",
		// Following files and logs.
		"tail -f build.log",
		"tail -F app.log",
		"tail -n 100 -f app.log",
		"tail -fn 20 app.log",
		"tail --follow=name app.log",
		"sudo tail -f /var/log/syslog",
		"sudo -u www tail -f /var/log/app.log",
		"docker compose logs -f",
		"docker compose logs --follow web",
		"docker-compose logs -f web",
		"docker logs -f web",
		"docker logs --follow web",
		"podman logs -f web",
		"kubectl logs -f deploy/web",
		"kubectl logs deploy/web --follow",
		"journalctl -f",
		"journalctl -u nginx -f",
		"journalctl --follow -u nginx",
		// Watchers.
		"watch -n 1 ls",
		"vitest --watch",
		"jest --watchAll",
		"tsc -w",
		"tsc --watch",
		"npx tsc -w -p .",
		"cargo watch -x test",
		"gh run watch 123",
		"gh pr checks --watch",
		"kubectl get pods -w",
		"kubectl get pods --watch",
		"kubectl port-forward svc/web 8080:80",
		// Dev servers and servers.
		"npm run dev",
		"npm start",
		"pnpm dev",
		"yarn dev",
		"bun run dev",
		"npm run dev:server",
		"npm run watch",
		"npm run start:prod",
		"pnpm --filter web dev",
		"pnpm -C web dev",
		"yarn workspace web dev",
		"npm --prefix web run dev",
		"cd web && npm run dev",
		"PORT=3000 npm start",
		"env PORT=3 npm run dev",
		"env -u DEBUG NODE_ENV=dev npm run dev",
		"(npm run dev)",
		"(cd web; npm run dev)",
		"{ npm run dev; }",
		"echo $(npm run dev)",
		"nohup npm run dev",
		"sudo -E npm run dev",
		"npx serve dist",
		"npx -y serve dist",
		"serve -s build",
		"http-server .",
		"vite",
		"vite dev",
		"vite --port 3000",
		"npx vite",
		"npx vite preview",
		"next dev",
		"npx next dev",
		"ng serve",
		"npx ng serve --port 4200",
		"nodemon app.js",
		"python3 -m http.server 8000",
		"python -m http.server",
		"python manage.py runserver",
		"python3 manage.py runserver 0.0.0.0:8000",
		"./manage.py runserver",
		"python -m django runserver",
		"n=${#args[@]}; npm run dev",
		"poetry run python manage.py runserver",
		"uvicorn app:app --reload",
		"python -m uvicorn app:app",
		"flask run",
		"flask --app hello run",
		"rails s",
		"bin/rails server",
		"bundle exec rails s",
		"php -S localhost:8000",
		"php artisan serve",
		"hugo server",
		"jupyter lab",
		"docker compose up",
		"docker compose up; ls -d",
		"docker-compose up --build",
		"docker compose -f dev.yml up web",
		"bash -c 'npm run dev' # starts the app",
	}
	for _, c := range blocked {
		if Check(c, false) == "" {
			t.Errorf("should block: %s", c)
		}
	}
	allowed := []string{
		"go test ./...",
		"ls",
		"sleep 2 && ls",
		"sleep 30",
		"sleep 59",
		"daleq submit --wait -- npm run dev",
		"daleq submit -- 'while ! curl x; do sleep 2; done'",
		"daleq submit -- bash -c 'tail -f x'",
		"cd /repo && daleq submit -- npm run dev",
		"npm run dev # daleq:allow",
		// Text, not commands: quoted strings, heredoc bodies, comments.
		"grep -r 'while' src",
		"grep -rn 'sleep 600' .",
		"echo 'npm run dev'",
		`git commit -m "docs: mention the --watch flag"`,
		`git commit -m "retry until the port is free instead of sleep 5"`,
		`git commit -m 'while true; do sleep 1; done is a polling loop'`,
		claudeCommit,
		`echo "wait until done, then sleep 1"`,
		"cat > notes.md <<'EOF'\nRun `npm run dev` and tail -f the log.\nwhile true; do sleep 60; done\nEOF",
		"cat <<EOF > notes.md\nsleep 600\nEOF\nls",
		"cat <<-EOF\n\tnpm run dev\n\tEOF",
		`gh pr create --title "Add --watch" --body "$(cat <<'EOF'
Use docker compose up and tail -f, sleep 120.
EOF
)"`,
		"go test ./... # then npm run dev",
		`printf '%s\n' "sleep 600"`,
		// Loops that do not poll.
		"ls | while read f; do wc -l $f; done",
		"git ls-files | while IFS= read -r f; do echo $f; done",
		"for f in *.go; do gofmt -l $f; done",
		"for f in a b; do echo $f; done; sleep 1",
		"while read l; do echo $l; sleep 1; done < list.txt",
		// Not servers.
		"npm run build",
		"npm test",
		"npm install serve",
		"npm i -D vite",
		"pnpm add -D nodemon",
		"yarn add watch",
		"npm create vite@latest app",
		"pip install uvicorn",
		"grep -rn uvicorn .",
		"npx vite build",
		"vite build",
		"vite build --mode staging",
		"vite --version",
		"npx serve --help",
		"next build",
		"ng build",
		"tsc -p .",
		"tsc --noEmit",
		"python manage.py migrate",
		"python script.py",
		"python -m pytest",
		"grep -rn runserver .",
		// Bounded or detached.
		"docker compose up -d",
		"docker compose up --detach web",
		"docker compose up --wait",
		"docker compose up --wait --wait-timeout 120",
		"docker compose logs",
		"docker logs --tail 100 web",
		"kubectl logs deploy/web",
		"journalctl -u nginx -n 50",
		"tail -n 100 app.log",
		"timeout 10 tail -f app.log",
		"timeout 30s npm run dev",
		"vitest run --watch=false",
		"jest --watchAll=false",
		"curl -w '%{http_code}' x",
		"grep -w foo x",
		"kubectl get pods",
		"gh run view 123",
		"$((1<<3))",
		"echo a <<< 'npm run dev'",
	}
	for _, c := range allowed {
		if why := Check(c, false); why != "" {
			t.Errorf("should allow %q (%s)", c, why)
		}
	}
	if Check("ls", true) == "" {
		t.Error("background runs go through daleq")
	}
	if Check("daleq submit -- make", true) != "" {
		t.Error("a background daleq call is fine")
	}
}

func TestCheckPowerShell(t *testing.T) {
	blocked := []string{
		"Start-Sleep 600",
		"Start-Sleep -Seconds 120",
		"start-sleep -s 90",
		"Start-Sleep -Milliseconds 600000",
		"sleep 300",
		"npm run dev",
		"Set-Location web; npm run dev",
		"& npm run dev",
		"pnpm --filter web dev",
		"Get-Content app.log -Wait",
		"Get-Content -Path app.log -Tail 20 -Wait",
		"gc app.log -wait",
		"while ($true) { Invoke-WebRequest http://localhost:3000 }",
		"for (;;) { ls }",
		"while (-not (Test-Path done)) { Start-Sleep 2 }",
		"do { $r = Test-NetConnection localhost -Port 3000 ; Start-Sleep -Seconds 1 } until ($r.TcpTestSucceeded)",
		"1..60 | ForEach-Object { Start-Sleep 5; curl.exe -s x }",
		"Wait-Process -Name node",
		"Wait-Job $job",
		"docker compose logs -f",
		"bash -c 'tail -f x.log'",
		"powershell -NoProfile -Command 'Start-Sleep 600'",
		"pwsh -c \"Get-Content x -Wait\"",
		"cmd /c \"npm run dev\"",
	}
	for _, c := range blocked {
		if CheckPowerShell(c, false) == "" {
			t.Errorf("should block: %s", c)
		}
	}
	allowed := []string{
		"Get-ChildItem",
		"Start-Sleep 5",
		"Start-Sleep -Milliseconds 500",
		"npm run build",
		"Get-Content app.log -Tail 50",
		`git commit -m "Start-Sleep 600 and npm run dev"`,
		"Write-Output 'while ($true) { Start-Sleep 1 }'",
		"git commit -F - @'\nwhile ($true) { npm run dev }\n'@",
		"Get-ChildItem C:\\temp\\ # npm run dev",
		"<# Start-Sleep 600 #> Get-Date",
		"foreach ($f in Get-ChildItem) { $f.Name }",
		"Wait-Process -Id 42 -Timeout 30",
		"daleq submit --wait -- npm run dev",
		"npm run dev # daleq:allow",
		`Write-Host "C:\path\" ; ls`,
		"'it''s npm run dev'",
	}
	for _, c := range allowed {
		if why := CheckPowerShell(c, false); why != "" {
			t.Errorf("should allow %q (%s)", c, why)
		}
	}
}

func TestPreToolUse(t *testing.T) {
	t.Setenv("DALEQ_HOOK", "")
	var out, errb bytes.Buffer
	in := strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"tail -f x.log"}}`)
	if code := PreToolUse(in, &out, &errb); code != 2 || !strings.Contains(errb.String(), "daleq") {
		t.Fatalf("%d %q", code, errb.String())
	}
	for _, s := range []string{"600000 ms", "--max-wait 110", "Bash timeout"} {
		if !strings.Contains(errb.String(), s) {
			t.Errorf("the message should mention %q: %s", s, errb.String())
		}
	}
	// A byte order mark (PowerShell pipes add one) must not turn the hook off.
	in = strings.NewReader("\xef\xbb\xbf" + `{"tool_name":"Bash","tool_input":{"command":"tail -f x.log"}}`)
	if code := PreToolUse(in, &out, &errb); code != 2 {
		t.Fatalf("with a BOM: %d", code)
	}
	in = strings.NewReader(`{"tool_name":"Read","tool_input":{}}`)
	if code := PreToolUse(in, &out, &errb); code != 0 {
		t.Fatal(code)
	}
	errb.Reset()
	in = strings.NewReader(`{"tool_name":"PowerShell","tool_input":{"command":"Start-Sleep 600"}}`)
	if code := PreToolUse(in, &out, &errb); code != 2 || !strings.Contains(errb.String(), "PowerShell timeout") {
		t.Fatalf("PowerShell: %d %q", code, errb.String())
	}
	in = strings.NewReader(`{"tool_name":"PowerShell","tool_input":{"command":"Get-ChildItem"}}`)
	if code := PreToolUse(in, &out, &errb); code != 0 {
		t.Fatalf("PowerShell: %d", code)
	}
}

func TestBackgroundRunsAreBlockedOnlyWhenStrict(t *testing.T) {
	bg := `{"tool_name":"Bash","tool_input":{"command":"go build ./...","run_in_background":true}}`
	var out, errb bytes.Buffer
	t.Setenv("DALEQ_HOOK", "")
	if code := PreToolUse(strings.NewReader(bg), &out, &errb); code != 0 {
		t.Fatalf("a short background command was blocked by default: %q", errb.String())
	}
	long := `{"tool_name":"Bash","tool_input":{"command":"tail -f x.log","run_in_background":true}}`
	if code := PreToolUse(strings.NewReader(long), &out, &errb); code != 2 {
		t.Fatal("a never-ending command must still be blocked in the background")
	}
	t.Setenv("DALEQ_HOOK", "strict")
	if code := PreToolUse(strings.NewReader(bg), &out, &errb); code != 2 {
		t.Fatal("DALEQ_HOOK=strict sends every background run to daleq")
	}
	psbg := `{"tool_name":"PowerShell","tool_input":{"command":"Get-ChildItem","run_in_background":true}}`
	if code := PreToolUse(strings.NewReader(psbg), &out, &errb); code != 2 {
		t.Fatal("DALEQ_HOOK=strict covers PowerShell background runs too")
	}
	t.Setenv("DALEQ_HOOK", "off")
	if code := PreToolUse(strings.NewReader(long), &out, &errb); code != 0 {
		t.Fatal("DALEQ_HOOK=off allows everything")
	}
}
