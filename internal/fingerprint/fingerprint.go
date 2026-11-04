// Package fingerprint hashes the state of a source tree, so an idempotency key changes when the code does:
// resubmitting after a cooldown with no edits attaches to the earlier run, after edits it runs again.
package fingerprint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Of returns a fingerprint of the git work tree containing dir (HEAD + tracked changes + untracked files), or ""
// when dir is not in a git work tree.
func Of(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		c := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		c.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		return c.Output()
	}
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	top := string(bytes.TrimSpace(root))
	h := sha256.New()
	head, _ := git("rev-parse", "HEAD") // empty in a repository without commits
	fmt.Fprintf(h, "head %s\n", bytes.TrimSpace(head))
	diff, err := git("diff", "HEAD", "--binary", "--no-ext-diff", "--no-color")
	if err != nil {
		diff, _ = git("diff", "--binary", "--no-ext-diff", "--no-color", "--cached")
	}
	fmt.Fprintf(h, "diff %d\n", len(diff))
	h.Write(diff)
	// From the top: run in a subdirectory, ls-files would list only that subtree, relative to it.
	untracked, _ := git("-C", top, "ls-files", "--others", "--exclude-standard", "-z")
	var hashed int64
	for _, name := range bytes.Split(untracked, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		path := filepath.Join(top, string(name))
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() {
			fmt.Fprintf(h, "u %s -\n", name)
			continue
		}
		// Hash contents up to a budget; past it, size + mtime stand in.
		if hashed+fi.Size() <= 64<<20 {
			if f, err := os.Open(path); err == nil {
				fh := sha256.New()
				n, _ := io.Copy(fh, f)
				f.Close()
				hashed += n
				fmt.Fprintf(h, "u %s %x\n", name, fh.Sum(nil))
				continue
			}
		}
		fmt.Fprintf(h, "u %s %d %d\n", name, fi.Size(), fi.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}
