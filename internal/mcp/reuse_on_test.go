//go:build !windows

package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubmitResultNamesTheGlobsItsKeyCovered(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	write := func(name, text string) { os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644) }
	write("main.go", "package main\n")
	write("README.md", "v1\n")
	write(".daleq.toml", "[tasks.test]\ncmd = \"echo tested\"\nreuse_on = [\"**/*.go\"]\n")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	globs := func(out map[string]any) string {
		l, _ := out["reuse_on"].([]any)
		parts := make([]string, len(l))
		for i, g := range l {
			parts[i], _ = g.(string)
		}
		return strings.Join(parts, " ")
	}
	// A task that narrows its key: the result names the globs, though the caller passed none.
	task := map[string]any{"task": "test", "cwd": dir, "wait_sec": 10}
	out, isErr := s.tool("daleq_submit", task)
	if isErr || out["state"] != "succeeded" || out["attached"] == true || globs(out) != "**/*.go" {
		t.Fatalf("first run: %v", out)
	}
	write("README.md", "v2\n")
	out, _ = s.tool("daleq_submit", task)
	next, _ := out["next"].(string)
	if out["attached"] != true || globs(out) != "**/*.go" || !strings.Contains(next, "files matching **/*.go (reuse_on: no other file was compared)") {
		t.Fatalf("a README edit must reuse it, and the result must say what the key covered: %v", out)
	}
	write("main.go", "package main // edited\n")
	if out, _ = s.tool("daleq_submit", task); out["attached"] == true || !strings.Contains(out["previous"].(string), "the source changed since") {
		t.Fatalf("an edited .go file must run it again: %v", out)
	}

	// The argument, with a glob that matches nothing: the whole tree, and the result says why.
	args := map[string]any{"cmd": "echo ran", "cwd": dir, "wait_sec": 10, "reuse_on": []string{"**/*.go", "go.sum"}}
	out, isErr = s.tool("daleq_submit", args)
	why, _ := out["reuse_fallback"].(string)
	if isErr || out["reuse_on"] != nil || !strings.Contains(why, `"go.sum" matches no file`) || !strings.Contains(why, "the key covers the whole tree") {
		t.Fatalf("fallback: %v", out)
	}
	write("README.md", "v3\n")
	if out, _ = s.tool("daleq_submit", args); out["attached"] == true {
		t.Fatalf("after a fallback any edit runs it again: %v", out)
	}
	out, _ = s.tool("daleq_submit", args)
	if next, _ = out["next"].(string); out["attached"] != true || !strings.Contains(next, "in the same tree") || out["reuse_fallback"] == nil {
		t.Fatalf("reused after a fallback: %v", out)
	}
	args["reuse_on"] = []string{"/abs"}
	if out, isErr = s.tool("daleq_submit", args); !isErr {
		t.Fatalf("an absolute glob must be refused: %v", out)
	}
}
