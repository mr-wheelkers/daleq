//go:build !windows

package server

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// goRepo is a git work tree with a committed Go file, go.mod and README.
func goRepo(t *testing.T) string {
	t.Helper()
	dir := gitRepo(t)
	for name, text := range map[string]string{"main.go": "package main\n", "go.mod": "module x\n", "README.md": "v1\n"} {
		os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644)
	}
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "files"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func TestReuseOnCoversOnlyMatchingFiles(t *testing.T) {
	d := newDaemon(t, Config{})
	dir := goRepo(t)
	write := func(name, text string) { os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644) }
	r := model.Request{Cmd: "echo go test", Cwd: dir, ReuseOn: []string{"**/*.go", "go.mod", "go.sum"}}
	// go.sum does not exist: one glob without a file and the key covers the whole tree, and the job says so.
	a, err := d.Submit(r)
	if err != nil || !strings.Contains(a.Request.ReuseFallback, `"go.sum" matches no file`) {
		t.Fatalf("a glob that matches nothing must fall back and say so: %v %q", err, a.Request.ReuseFallback)
	}
	waitDone(t, d, a.ID)
	if b, _ := d.Submit(r); !b.Attached || b.Request.ReuseFallback == "" {
		t.Fatalf("unchanged tree: attached %v, fallback %q", b.Attached, b.Request.ReuseFallback)
	}
	write("README.md", "v2\n")
	if b, _ := d.Submit(r); b.Attached {
		t.Fatal("after falling back to the whole tree, a README edit must run it again")
	} else {
		waitDone(t, d, b.ID)
	}

	write("go.sum", "\n") // now every glob has a file: the key covers them, and only them
	c, _ := d.Submit(r)
	if c.Attached || c.Request.ReuseFallback != "" {
		t.Fatalf("first run with a narrowed key: attached %v, fallback %q", c.Attached, c.Request.ReuseFallback)
	}
	waitDone(t, d, c.ID)
	write("README.md", "v3\n")
	e, _ := d.Submit(r)
	if !e.Attached || e.ID != c.ID || len(e.Request.ReuseOn) != 3 || e.Request.ReuseFallback != "" {
		t.Fatalf("a README edit must not rerun a job keyed on Go files: attached %v, %+v", e.Attached, e.Request)
	}
	// Without the globs the same command is keyed on the whole tree: the narrowed result is not its result.
	whole := r
	whole.ReuseOn = nil
	if f, _ := d.Submit(whole); f.Attached {
		t.Fatal("a submit without reuse_on reused a result keyed on a few files")
	} else {
		waitDone(t, d, f.ID)
	}

	write("main.go", "package main // edited\n")
	g, _ := d.Submit(r)
	if g.Attached {
		t.Fatal("an edited .go file must run it again")
	}
	waitDone(t, d, g.ID)
	write("extra.go", "package main\n") // untracked
	h, _ := d.Submit(r)
	if h.Attached {
		t.Fatal("a new untracked .go file must run it again")
	}
	waitDone(t, d, h.ID)
	if i, _ := d.Submit(r); !i.Attached || i.ID != h.ID {
		t.Fatal("nothing changed since: reuse the latest run")
	}

	// A fallen-back submit that matches a whole-tree result still says that it fell back.
	k, _ := d.Submit(whole)
	waitDone(t, d, k.ID)
	r.ReuseOn = []string{"**/*.rs"}
	j, _ := d.Submit(r)
	if !j.Attached || j.ID != k.ID || !strings.Contains(j.Request.ReuseFallback, `"**/*.rs" matches no file`) {
		t.Fatalf("attached %v to a whole-tree result, fallback %q", j.Attached, j.Request.ReuseFallback)
	}
	r.ReuseOn = []string{"/abs/*.go"}
	if _, err := d.Submit(r); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("an absolute glob must be refused: %v", err)
	}
}
