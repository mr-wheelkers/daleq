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
