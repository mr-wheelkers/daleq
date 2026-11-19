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
	"strings"
	"time"
	"unicode"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Of returns a fingerprint of the git work tree containing dir (HEAD + tracked changes + untracked files), or ""
// when dir is not in a git work tree.
func Of(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		c := proc.Hidden(exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...))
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

// OfCommand is Of(dir) plus the contents of the files cmd reads, so a job that reads a gitignored input
// (`pilot replay .pilot/s05.json`) runs again when that file changes, though the tree's fingerprint does not.
// Inputs are words of cmd (or the value of a --flag=PATH) that exist as regular files, relative to dir, except
// what the command writes: redirect targets, -o/--output/--out values and the declared outputs. Directories named
// in cmd are not walked. "" when dir is not in a git work tree, like Of.
func OfCommand(dir, cmd string, outputs []string) string {
	return withNamed(Of(dir), dir, cmd, outputs)
}

// withNamed adds the files cmd names to base, a fingerprint of the tree (see OfCommand).
func withNamed(base, dir, cmd string, outputs []string) string {
	if base == "" {
		return ""
	}
	files := NamedFiles(dir, cmd, outputs)
	if len(files) == 0 {
		return base
	}
	h := sha256.New()
	fmt.Fprintf(h, "tree %s\n", base)
	var hashed int64
	for _, path := range files {
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if hashed+fi.Size() <= 64<<20 {
			if f, err := os.Open(path); err == nil {
				fh := sha256.New()
				n, _ := io.Copy(fh, f)
				f.Close()
				hashed += n
				fmt.Fprintf(h, "f %s %x\n", path, fh.Sum(nil))
				continue
			}
		}
		fmt.Fprintf(h, "f %s %d %d\n", path, fi.Size(), fi.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// outputFlags take the path a command writes as their value.
var outputFlags = map[string]bool{"-o": true, "-O": true, "--output": true, "--out": true, "--output-file": true, "--outfile": true}

// NamedFiles lists the existing regular files cmd reads, as absolute paths, at most 64 (see OfCommand).
func NamedFiles(dir, cmd string, outputs []string) []string {
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(dir, p)
	}
	written := map[string]bool{}
	for _, o := range outputs {
		written[abs(o)] = true
	}
	// Words, with redirections (>, >>, 2>, &>) as words of their own so the target after one is known.
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range cmd {
		switch {
		case unicode.IsSpace(r) || strings.ContainsRune(";|&<()'\"`", r):
			flush()
		case r == '>':
			if w := cur.String(); w != "" && strings.Trim(w, "0123456789") == "" {
				cur.Reset() // the fd of 2>
			}
			flush()
			words = append(words, ">")
		default:
			cur.WriteRune(r)
		}
	}
	flush()

	var out []string
	seen := map[string]bool{}
	for i, w := range words {
		if w == ">" || (i > 0 && (words[i-1] == ">" || outputFlags[words[i-1]])) {
			continue
		}
		if strings.HasPrefix(w, "-") {
			flag, v, ok := strings.Cut(w, "=")
			if !ok || outputFlags[flag] {
				continue
			}
			w = v
		}
		if w == "" || strings.ContainsAny(w, "$*?[") {
			continue
		}
		path := abs(w)
		if seen[path] || written[path] {
			continue
		}
		seen[path] = true
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
			if out = append(out, path); len(out) == 64 {
				break
			}
		}
	}
	return out
}
