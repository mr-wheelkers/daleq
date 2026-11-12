package snapshot

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command(args[0], args[1:]...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return string(out)
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

// A repository with a remote that has the first commit, a second commit it does not have, an edited file, an
// untracked file and an ignored one. The snapshot rebuilds exactly the work tree elsewhere, minus what is ignored,
// and leaves the repository as it was.
func TestTakeAndCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	run(t, base, "git", "init", "-q", "--bare", remote)
	src := filepath.Join(base, "src")
	run(t, base, "git", "init", "-q", src)
	write(t, filepath.Join(src, "a.txt"), "one\n")
	write(t, filepath.Join(src, ".gitignore"), "build/\n")
	write(t, filepath.Join(src, "sub", "b.txt"), "b\n")
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "first")
	run(t, src, "git", "remote", "add", "origin", remote)
	run(t, src, "git", "push", "-q", "origin", "HEAD:refs/heads/main")
	run(t, src, "git", "fetch", "-q", "origin")
	write(t, filepath.Join(src, "c.txt"), "unpushed\n")
	run(t, src, "git", "add", "c.txt")
	run(t, src, "git", "commit", "-q", "-m", "second")
	write(t, filepath.Join(src, "a.txt"), "one\nedited\n")
	write(t, filepath.Join(src, "new.txt"), "untracked\n")
	write(t, filepath.Join(src, "build", "out.bin"), "ignored\n")
	write(t, filepath.Join(src, "staged.txt"), "staged\n")
	run(t, src, "git", "add", "staged.txt")
	before := run(t, src, "git", "status", "--porcelain")

	here := blob.Store{Root: filepath.Join(base, "blobs-here")}
	snap, err := Take(filepath.Join(src, "sub"), here)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Bundle == "" || snap.Patch == "" || snap.Rel != "sub" || snap.Remote != remote {
		t.Fatalf("%+v", snap)
	}
	if after := run(t, src, "git", "status", "--porcelain"); after != before {
		t.Fatalf("snapshot changed the repository:\nbefore %q\nafter  %q", before, after)
	}

	node := filepath.Join(base, "node")
	there := blob.Store{Root: filepath.Join(node, "blobs")}
	fetched := 0
	fetch := func(sha string) (io.ReadCloser, error) { fetched++; return here.Open(sha) }
	cwd, err := Checkout(context.Background(), node, "job1", snap, there, fetch, t.Logf, nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Dir(cwd)
	for path, want := range map[string]string{
		"a.txt": "one\nedited\n", "c.txt": "unpushed\n", "new.txt": "untracked\n", "staged.txt": "staged\n",
		"sub/b.txt": "b\n", "build/out.bin": "<missing>",
	} {
		if got := read(t, filepath.Join(wt, path)); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if fetched != 2 {
		t.Errorf("fetched %d blobs, want 2", fetched)
	}

	// A second job from the same source reuses the repository and the blobs.
	if _, err := Checkout(context.Background(), node, "job2", snap, there, fetch, t.Logf, nil); err != nil {
		t.Fatal(err)
	}
	if fetched != 2 {
		t.Errorf("blobs fetched again: %d", fetched)
	}
	Remove(node, "job1")
	if _, err := os.Stat(wt); err == nil {
		t.Error("worktree left behind")
	}
	if Fingerprint(snap) == "" {
		t.Fatal("empty fingerprint")
	}
}

func TestTakeOutsideGit(t *testing.T) {
	if _, err := Take(t.TempDir(), blob.Store{Root: t.TempDir()}); err != ErrNotGit {
		t.Fatalf("%v", err)
	}
}

func TestRemoteWithoutCredentials(t *testing.T) {
	if got := withoutCredentials("https://me:ghp_token@github.com/o/r.git"); got != "https://github.com/o/r.git" {
		t.Fatal(got)
	}
	if got := withoutCredentials("git@github.com:o/r.git"); got != "git@github.com:o/r.git" {
		t.Fatal(got)
	}
}

// A snapshot comes from another machine: nothing in it may reach git as an option, a command-running transport
// or a path outside the work tree.
func TestValidate(t *testing.T) {
	head := "0123456789abcdef0123456789abcdef01234567"
	abs := "/srv/git/r.git"
	if runtime.GOOS == "windows" {
		abs = `C:\git\r.git`
	}
	for _, r := range []string{"", "https://github.com/o/r.git", "http://git.local/r", "ssh://git@host:22/o/r", "git://host/r",
		"file:///srv/r.git", "git@github.com:o/r.git", "host.example:o/r", abs} {
		if err := Validate(&model.Snapshot{Head: head, Rel: ".", Remote: r}); err != nil {
			t.Errorf("remote %q refused: %v", r, err)
		}
	}
	for _, r := range []string{"--upload-pack=touch /tmp/pwned", "-u", "ext::sh -c touch% /tmp/pwned", "fd::17", "foo::bar",
		"evil://host/r", "https://host/r\nx", "-oProxyCommand=x:y", "a/b:c"} {
		if err := Validate(&model.Snapshot{Head: head, Rel: ".", Remote: r}); err == nil {
			t.Errorf("remote %q accepted", r)
		}
	}
	for _, h := range []string{"", "HEAD", "--output=/tmp/x", "-1", "0123456789ABCDEF0123456789ABCDEF01234567", head[:39], head + "^{commit}"} {
		if err := Validate(&model.Snapshot{Head: h, Rel: "."}); err == nil {
			t.Errorf("head %q accepted", h)
		}
	}
	for _, rel := range []string{".", "sub", "a/b", `a\b`} {
		if err := Validate(&model.Snapshot{Head: head, Rel: rel}); err != nil {
			t.Errorf("rel %q refused: %v", rel, err)
		}
	}
	for _, rel := range []string{"", "..", "../x", `..\..\x`, "a/../../x", "/etc", `C:\x`, `\\srv\s`} {
		if err := Validate(&model.Snapshot{Head: head, Rel: rel}); err == nil {
			t.Errorf("rel %q accepted", rel)
		}
	}
}

// Checkout refuses a hostile snapshot before running git, so an option-shaped remote or head runs nothing.
func TestCheckoutRefusesHostileSnapshot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	node := t.TempDir()
	marker := filepath.Join(node, "pwned")
	head := "0123456789abcdef0123456789abcdef01234567"
	for _, s := range []*model.Snapshot{
		{Head: head, Rel: ".", Remote: "--upload-pack=touch " + marker},
		{Head: head, Rel: ".", Remote: "ext::touch " + marker},
		{Head: "--output=" + marker, Rel: "."},
		{Head: head, Rel: "../../x"},
	} {
		if _, err := Checkout(context.Background(), node, "job", s, blob.Store{Root: filepath.Join(node, "blobs")}, nil, t.Logf, nil); err == nil {
			t.Errorf("%+v accepted", s)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%+v ran a command", s)
		}
	}
}

// A clone with core.autocrlf=true has CRLF in its work tree and LF in its commits. Its snapshot carries only the
// real edits, as LF: a clean tree arrives clean, and a script runs on Linux.
func TestSnapshotOfAutocrlfCloneShipsCommittedLineEndings(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	base := t.TempDir()
	src := filepath.Join(base, "src")
	run(t, base, "git", "init", "-q", src)
	run(t, src, "git", "config", "core.autocrlf", "true")
	write(t, filepath.Join(src, "run.sh"), "#!/bin/sh\necho ok\n")
	write(t, filepath.Join(src, "a.txt"), "one\n")
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "first")
	// The work tree as a Windows checkout has it.
	write(t, filepath.Join(src, "run.sh"), "#!/bin/sh\r\necho ok\r\n")
	write(t, filepath.Join(src, "a.txt"), "one\r\n")
	old := Warnf
	Warnf = t.Logf // a retry is logged: how often git needs one shows in -v
	defer func() { Warnf = old }()
	here := blob.Store{Root: filepath.Join(base, "blobs-here")}
	snap, err := Take(src, here)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Patch != "" {
		t.Fatalf("a clean autocrlf tree made a patch")
	}
	write(t, filepath.Join(src, "a.txt"), "one\r\ntwo\r\n")
	if snap, err = Take(src, here); err != nil || snap.Patch == "" {
		t.Fatalf("an edit made no patch: %v", err)
	}
	rc, err := here.Open(snap.Patch)
	if err != nil {
		t.Fatal(err)
	}
	patch, _ := io.ReadAll(rc)
	rc.Close()
	if files := crlfAdded(patch); len(files) > 0 {
		t.Fatalf("the patch adds CRLF lines to %v:\n%q", files, patch)
	}
	node := filepath.Join(base, "node")
	fetch := func(sha string) (io.ReadCloser, error) { return here.Open(sha) }
	cwd, err := Checkout(context.Background(), node, "j", snap, blob.Store{Root: filepath.Join(node, "blobs")}, fetch, t.Logf, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(cwd, "run.sh")); got != "#!/bin/sh\necho ok\n" {
		t.Errorf("run.sh %q", got)
	}
	if got := read(t, filepath.Join(cwd, "a.txt")); got != "one\ntwo\n" {
		t.Errorf("a.txt %q", got)
	}
}

func TestCrlfAdded(t *testing.T) {
	patch := "diff --git a/x.txt b/x.txt\n--- a/x.txt\n+++ b/x.txt\n@@ -1 +1,2 @@\n-one\n+one\r\n+two\r\n" +
		"diff --git a/y.txt b/y.txt\n--- a/y.txt\n+++ b/y.txt\n@@ -1 +1 @@\n-a\r\n+b\n"
	if got := crlfAdded([]byte(patch)); len(got) != 1 || got[0] != "x.txt" {
		t.Fatalf("%v", got)
	}
}

// Only what git itself converts on add is staged as LF: a -text file keeps its CRLF.
func TestConvertingOnAddFollowsGitsRules(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	src := filepath.Join(t.TempDir(), "src")
	run(t, filepath.Dir(src), "git", "init", "-q", src)
	run(t, src, "git", "config", "core.autocrlf", "true")
	write(t, filepath.Join(src, ".gitattributes"), "*.raw -text\n*.txt text\n")
	write(t, filepath.Join(src, "keep.raw"), "a\r\n")
	write(t, filepath.Join(src, "conv.txt"), "a\r\n")
	write(t, filepath.Join(src, "plain.md"), "a\r\n")
	got := convertingOnAdd(context.Background(), src, gitEnv(), []string{"keep.raw", "conv.txt", "plain.md"})
	if strings.Join(got, ",") != "conv.txt,plain.md" {
		t.Fatalf("converting: %v", got)
	}
	run(t, src, "git", "config", "core.autocrlf", "false")
	got = convertingOnAdd(context.Background(), src, gitEnv(), []string{"keep.raw", "conv.txt", "plain.md"})
	if strings.Join(got, ",") != "conv.txt" {
		t.Fatalf("converting without autocrlf: %v", got)
	}
}
