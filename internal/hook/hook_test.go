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
		"daleq submit --wait -- npm run dev",
		"npm run dev # daleq:allow",
		"grep -r 'while' src",
		"npm run build",
		"ls | while read f; do wc -l $f; done",
		"git ls-files | while IFS= read -r f; do echo $f; done",
		"pip install uvicorn",
		"grep -rn uvicorn .",
		"cd /repo && daleq submit -- npm run dev",
		"daleq submit -- 'while ! curl x; do sleep 2; done'",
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
		t.Error("background runs go through daleq")
	}
}

func TestPreToolUse(t *testing.T) {
	var out, errb bytes.Buffer
	in := strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"tail -f x.log"}}`)
	if code := PreToolUse(in, &out, &errb); code != 2 || !strings.Contains(errb.String(), "daleq") {
		t.Fatalf("%d %q", code, errb.String())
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
	t.Setenv("DALEQ_HOOK", "off")
	if code := PreToolUse(strings.NewReader(long), &out, &errb); code != 0 {
		t.Fatal("DALEQ_HOOK=off allows everything")
	}
}
