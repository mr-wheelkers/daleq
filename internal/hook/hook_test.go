package hook

import (
	"bytes"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	blocked := []string{
		"while ! curl -s localhost:3000; do sleep 2; done",
		"until [ -f done ]; do sleep 5; done",
		"sleep 600 && echo later",
		"tail -f build.log",
		"npm run dev",
		"pnpm dev",
		"docker compose up",
		"gh run watch 123",
		"vitest --watch",
		"python3 -m http.server 8000",
		"sleep 5m",
		"tail -F app.log",
		"tail -n 100 -f app.log",
		"jest --watchAll",
		"npx serve dist",
		"docker compose up; ls -d",
		"cd web && npm run dev",
		"PORT=3000 npm start",
		"until curl -sf localhost:8080; do sleep 1; done",
		"for i in 1 2 3; do echo; done; while true; do sleep 5; done",
	}
	for _, c := range blocked {
		if Check(c, false) == "" {
			t.Errorf("should block: %s", c)
		}
	}
	allowed := []string{
		"go test ./...",
		"sleep 2 && ls",
		"docker compose up -d",
		"taskd submit --wait -- npm run dev",
		"npm run dev # taskd:allow",
		"grep -r 'while' src",
		"npm run build",
		"ls | while read f; do wc -l $f; done",
		"git ls-files | while IFS= read -r f; do echo $f; done",
		"pip install uvicorn",
		"grep -rn uvicorn .",
		"cd /repo && taskd submit -- npm run dev",
		"taskd submit -- 'while ! curl x; do sleep 2; done'",
		"vitest run --watch=false",
		"echo 'npm run dev'",
		"sleep 30",
	}
	for _, c := range allowed {
		if why := Check(c, false); why != "" {
			t.Errorf("should allow %s (%s)", c, why)
		}
	}
	if Check("ls", true) == "" {
		t.Error("background runs go through taskd")
	}
}

func TestPreToolUse(t *testing.T) {
	var out, errb bytes.Buffer
	in := strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"tail -f x.log"}}`)
	if code := PreToolUse(in, &out, &errb); code != 2 || !strings.Contains(errb.String(), "taskd") {
		t.Fatalf("%d %q", code, errb.String())
	}
	in = strings.NewReader(`{"tool_name":"Read","tool_input":{}}`)
	if code := PreToolUse(in, &out, &errb); code != 0 {
		t.Fatal(code)
	}
}
