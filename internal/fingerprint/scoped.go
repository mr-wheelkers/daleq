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
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Scoped is OfCommand with the tree part narrowed to the files matching globs (reuse_on), so an edit elsewhere
// (a README) leaves the fingerprint as it was. It covers the contents of the tracked and the untracked files that
// match, not HEAD: a commit that changes none of them changes nothing. Gitignored files are not looked at, as in
// Of; the files cmd names are still added. Globs are relative to dir; ../ may reach up inside the checkout.
//
// It fails closed. When the globs cannot stand for the tree (one matches no file, one leaves the checkout, the
// checkout holds a submodule, git cannot list the files), whole says why and fp is OfCommand's, the whole tree's.
// A glob that matches nothing would otherwise give a fingerprint that never changes, and every later run would
// be reused. No globs: OfCommand.
func Scoped(dir, cmd string, outputs, globs []string) (fp, whole string) {
	if len(globs) == 0 {
		return OfCommand(dir, cmd, outputs), ""
	}
	base, why := ofGlobs(dir, globs)
	if why != "" {
		return OfCommand(dir, cmd, outputs), why + ": the key covers the whole tree"
	}
	return withNamed(base, dir, cmd, outputs), ""
}

// CheckGlobs reports the first glob that can never be used: an empty or absolute one, or one path.Match rejects.
func CheckGlobs(globs []string) error {
	for _, g := range globs {
		s := filepath.ToSlash(g)
		if strings.TrimSpace(g) == "" || strings.HasPrefix(s, "/") || filepath.VolumeName(g) != "" {
			return fmt.Errorf("reuse_on %q: a glob is a path relative to the job's directory, e.g. \"**/*.go\"", g)
		}
		for _, seg := range strings.Split(s, "/") {
			if _, err := path.Match(seg, ""); err != nil {
				return fmt.Errorf("reuse_on %q: %v", g, err)
			}
		}
	}
	return nil
}

// globMatch matches a path against a glob, both split at "/". * ? and [a-z] match within one name, as in
// path.Match; a ** segment matches any number of directories, none included ("**/*.go" matches main.go).
func globMatch(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if globMatch(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], name[0]); !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// ofGlobs fingerprints the files of dir's work tree that match globs. why is set when they cannot be used (see
// Scoped). Both are empty outside a git work tree, as with Of.
func ofGlobs(dir string, globs []string) (fp, why string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		c := proc.Hidden(exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...))
		c.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		return c.Output()
	}
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return "", ""
	}
	top := string(bytes.TrimSpace(root))
	prefix, _ := git("rev-parse", "--show-prefix") // "pkg/sub/" below the top, "" at it
	if err := CheckGlobs(globs); err != nil {
		return "", err.Error()
	}
	h := sha256.New()
	pats := make([][]string, len(globs))
	for i, g := range globs {
		s := filepath.ToSlash(g)
		if strings.HasSuffix(s, "/") {
			s += "**" // a directory: everything in it
		}
		p := path.Clean(string(bytes.TrimSpace(prefix)) + s)
		if p == ".." || strings.HasPrefix(p, "../") {
			return "", fmt.Sprintf("reuse_on %q reaches outside the checkout", g)
		}
		pats[i] = strings.Split(p, "/")
		fmt.Fprintf(h, "reuse_on %s\n", p)
	}
	// From the top, as in Of. -s gives the mode of tracked entries: 160000 is a submodule.
	tracked, err := git("-C", top, "ls-files", "-s", "-z")
	untracked, err2 := git("-C", top, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil || err2 != nil {
		return "", "git could not list the files for reuse_on"
	}
	seen := map[string]bool{}
	var names []string
	for _, e := range bytes.Split(tracked, []byte{0}) {
		meta, name, ok := strings.Cut(string(e), "\t")
		if !ok {
			continue
		}
		if strings.HasPrefix(meta, "160000 ") {
			return "", fmt.Sprintf("reuse_on cannot see into the submodule %s", name)
		}
		if !seen[name] { // an unmerged path is listed once per stage
			seen[name] = true
			names = append(names, name)
		}
	}
	for _, e := range bytes.Split(untracked, []byte{0}) {
		name := string(e)
		if strings.HasSuffix(name, "/") { // git lists a repository inside this one as a directory
			return "", fmt.Sprintf("reuse_on cannot see into the nested repository %s", name)
		}
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	matched := make([]bool, len(pats))
	var hashed int64
	for _, name := range names {
		parts, hit := strings.Split(name, "/"), false
		for i, p := range pats {
			if globMatch(p, parts) {
				matched[i], hit = true, true
			}
		}
		if !hit {
			continue
		}
		file := filepath.Join(top, filepath.FromSlash(name))
		fi, err := os.Lstat(file)
		switch {
		case err != nil: // tracked and deleted
			fmt.Fprintf(h, "f %s -\n", name)
			continue
		case fi.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(file)
			fmt.Fprintf(h, "f %s -> %s\n", name, target)
			continue
		case !fi.Mode().IsRegular():
			fmt.Fprintf(h, "f %s %s\n", name, fi.Mode().Type())
			continue
		}
		x := fi.Mode().Perm()&0o111 != 0 // the executable bit, which a diff shows too
		// Contents up to the budget of Of; past it, size + mtime stand in.
		if hashed+fi.Size() <= 64<<20 {
			if f, err := os.Open(file); err == nil {
				fh := sha256.New()
				n, _ := io.Copy(fh, f)
				f.Close()
				hashed += n
				fmt.Fprintf(h, "f %s %v %x\n", name, x, fh.Sum(nil))
				continue
			}
		}
		fmt.Fprintf(h, "f %s %v %d %d\n", name, x, fi.Size(), fi.ModTime().UnixNano())
	}
	for i, ok := range matched {
		if !ok {
			return "", fmt.Sprintf("reuse_on %q matches no file (gitignored files are not looked at)", globs[i])
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:24], ""
}
