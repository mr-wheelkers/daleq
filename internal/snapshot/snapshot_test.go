package snapshot

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/blob"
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
