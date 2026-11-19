package fingerprint

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func scopedRepo(t *testing.T, files map[string]string) (dir string, git func(args ...string)) {
	t.Helper()
	dir = t.TempDir()
	git = func(args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	git("init", "-q")
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(text), 0o644)
	}
	git("add", "-A")
	git("commit", "-q", "--allow-empty", "-m", "x")
	return dir, git
}

func TestScopedCoversOnlyTheFilesItsGlobsMatch(t *testing.T) {
	dir, git := scopedRepo(t, map[string]string{"go.mod": "module x\n", "main.go": "package main\n",
		"pkg/a/a.go": "package a\n", "README.md": "v1\n", ".gitignore": "*.gen.go\n"})
	globs := []string{"**/*.go", "go.mod"}
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scoped := func() string {
		t.Helper()
		fp, whole := Scoped(dir, "go test ./...", nil, globs)
		if fp == "" || whole != "" {
			t.Fatalf("Scoped = %q, whole %q", fp, whole)
		}
		return fp
	}
	before := scoped()
	if before == OfCommand(dir, "go test ./...", nil) {
		t.Fatal("a scoped fingerprint must never equal the whole tree's: the two keys are not interchangeable")
	}

	write("README.md", "v2\n")
	if scoped() != before {
		t.Fatal("a README edit changed a fingerprint scoped to Go files")
	}
	git("commit", "-q", "-am", "docs") // HEAD moves, the Go files do not
	if scoped() != before {
		t.Fatal("a commit that touches no matching file changed the fingerprint")
	}
	write("notes.txt", "untracked, not matching\n")
	write("pkg/a/a.gen.go", "package a // gitignored\n")
	if scoped() != before {
		t.Fatal("an untracked file that matches no glob, or a gitignored one, changed the fingerprint")
	}

	write("pkg/a/a.go", "package a // edited\n")
	edited := scoped()
	if edited == before {
		t.Fatal("editing a tracked .go file must change the fingerprint")
	}
	write("pkg/a/a.go", "package a\n")
	if scoped() != before {
		t.Fatal("the same contents give the same fingerprint")
	}
	write("pkg/b/new.go", "package b\n")
	untracked := scoped()
	if untracked == before {
		t.Fatal("a new untracked .go file must change the fingerprint")
	}
	write("pkg/b/new.go", "package b // edited\n")
	if scoped() == untracked {
		t.Fatal("editing an untracked .go file must change the fingerprint")
	}
	os.Remove(filepath.Join(dir, "pkg", "b", "new.go"))
	os.Remove(filepath.Join(dir, "main.go"))
	if scoped() == before {
		t.Fatal("deleting a tracked .go file must change the fingerprint")
	}
	write("main.go", "package main\n")
	os.Chmod(filepath.Join(dir, "go.mod"), 0o755)
	if fi, _ := os.Stat(filepath.Join(dir, "go.mod")); fi.Mode().Perm()&0o100 != 0 && scoped() == before {
		t.Fatal("making a matching file executable must change the fingerprint")
	}
	os.Chmod(filepath.Join(dir, "go.mod"), 0o644)

	// Other globs are another key, and the files the command names still count.
	if fp, _ := Scoped(dir, "go test ./...", nil, []string{"**/*.go"}); fp == before {
		t.Fatal("other globs must give another fingerprint")
	}
	write("pkg/a/a.gen.go", "package a // v1\n")
	named, _ := Scoped(dir, "gen pkg/a/a.gen.go", nil, globs)
	write("pkg/a/a.gen.go", "package a // v2\n")
	if again, _ := Scoped(dir, "gen pkg/a/a.gen.go", nil, globs); again == named {
		t.Fatal("a gitignored input the command names must still change the fingerprint")
	}

	// From a subdirectory: globs are relative to it, and ../ reaches up inside the checkout.
	sub := filepath.Join(dir, "pkg", "a")
	subFP := func() string {
		t.Helper()
		fp, whole := Scoped(sub, "go test .", nil, []string{"*.go", "../../go.mod"})
		if fp == "" || whole != "" {
			t.Fatalf("from a subdirectory: %q, whole %q", fp, whole)
		}
		return fp
	}
	inSub := subFP()
	write("main.go", "package main // not under pkg/a\n")
	if subFP() != inSub {
		t.Fatal("*.go in pkg/a must not cover main.go at the top")
	}
	write("go.mod", "module y\n")
	if subFP() == inSub {
		t.Fatal("../../go.mod must cover the top's go.mod")
	}
}

func TestScopedFailsClosed(t *testing.T) {
	dir, git := scopedRepo(t, map[string]string{"main.go": "package main\n", "README.md": "v1\n", ".gitignore": "out/\n"})
	os.Mkdir(filepath.Join(dir, "out"), 0o755)
	os.WriteFile(filepath.Join(dir, "out", "gen.json"), []byte("{}"), 0o644)
	whole := OfCommand(dir, "go test ./...", nil)
	for _, c := range []struct {
		globs []string
		why   string
	}{
		{[]string{"**/*.rs"}, `"**/*.rs" matches no file`},
		{[]string{"**/*.go", "go.sum"}, `"go.sum" matches no file`}, // one glob that matches nothing is enough: a typo must not narrow the key
		{[]string{"out/*.json"}, `"out/*.json" matches no file (gitignored`},
		{[]string{"../*.go"}, "reaches outside the checkout"},
		{[]string{"/etc/passwd"}, "relative to the job's directory"},
		{[]string{"[a-.go"}, "syntax error"},
		{[]string{""}, "relative to the job's directory"},
	} {
		fp, why := Scoped(dir, "go test ./...", nil, c.globs)
		if fp != whole {
			t.Errorf("%q: fingerprint %q, want the whole tree's %q", c.globs, fp, whole)
		}
		if !strings.Contains(why, c.why) || !strings.HasSuffix(why, "the key covers the whole tree") {
			t.Errorf("%q: why = %q, want it to say %q and that the whole tree is covered", c.globs, why, c.why)
		}
	}
	// So a fallen-back key still changes with any edit.
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("v2\n"), 0o644)
	if fp, _ := Scoped(dir, "go test ./...", nil, []string{"**/*.rs"}); fp == whole {
		t.Fatal("after falling back, a README edit must change the fingerprint")
	}

	// A repository inside this one, tracked (a submodule) or not: its files are not in git's listing.
	inner := filepath.Join(dir, "vendor", "lib")
	os.MkdirAll(inner, 0o755)
	os.WriteFile(filepath.Join(inner, "lib.go"), []byte("package lib\n"), 0o644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", inner}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if _, why := Scoped(dir, "go test ./...", nil, []string{"**/*.go"}); !strings.Contains(why, "nested repository vendor/lib/") {
		t.Errorf("untracked nested repository: why = %q", why)
	}
	git("add", "vendor/lib") // a gitlink, as a submodule has
	if _, why := Scoped(dir, "go test ./...", nil, []string{"**/*.go"}); !strings.Contains(why, "submodule vendor/lib") {
		t.Errorf("submodule: why = %q", why)
	}

	// Outside git nothing is known, with or without globs: no fingerprint, so no reuse.
	if fp, why := Scoped(t.TempDir(), "true", nil, []string{"**/*.go"}); fp != "" || why != "" {
		t.Errorf("outside git: %q %q", fp, why)
	}
	// No globs is the whole tree, silently.
	if fp, why := Scoped(dir, "true", nil, nil); fp != OfCommand(dir, "true", nil) || why != "" {
		t.Errorf("no globs: %q %q", fp, why)
	}
}

func TestGlobMatch(t *testing.T) {
	for _, c := range []struct {
		glob, name string
		want       bool
	}{
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"**/*.go", "a/b/c.got", false},
		{"*.go", "a/b.go", false},
		{"go.mod", "go.mod", true},
		{"go.mod", "sub/go.mod", false},
		{"src/**", "src/a/b.ts", true},
		{"src/**", "lib/a.ts", false},
		{"src/**/*.ts", "src/a.ts", true},
		{"src/**/test/*.ts", "src/x/y/test/a.ts", true},
		{"src/**/test/*.ts", "src/x/y/a.ts", false},
		{"**", "anything/at/all", true},
		{"a/?.[ch]", "a/x.h", true},
		{"a/?.[ch]", "a/xy.h", false},
		{"**/testdata/**", "pkg/testdata/in/1.json", true},
		{"**/testdata/**", "pkg/data/1.json", false},
	} {
		if got := globMatch(strings.Split(c.glob, "/"), strings.Split(c.name, "/")); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", c.glob, c.name, got, c.want)
		}
	}
}
