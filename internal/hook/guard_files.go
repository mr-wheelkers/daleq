package hook

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// fileRule names the files of one kind the guard keeps as they are. Patterns read like .gitignore lines: one
// without a slash matches a file name at any depth, one with a slash is matched from the root of the checkout
// (start it with **/ for any depth), ** crosses directories, {a,b} is either, and a directory covers what is in it.
type fileRule struct {
	kind     string // "test file" or "snapshot"
	lang     string
	patterns []string
}

const jsExt = "{js,jsx,ts,tsx,mjs,cjs,mts,cts}"

// fileRules is the table of protected files. Add a language by adding a row.
var fileRules = []fileRule{
	{"test file", "Go", []string{"*_test.go"}},
	{"test file", "Swift", []string{"*Tests.swift", "*Test.swift", "**/Tests/**", "**/*Tests/**/*.swift"}},
	{"test file", "JavaScript and TypeScript", []string{"*.test." + jsExt, "*.spec." + jsExt, "*.cy." + jsExt,
		"**/__tests__/**"}},
	{"test file", "Python", []string{"test_*.py", "*_test.py", "conftest.py", "**/tests/**/*.py"}},
	{"test file", "Rust", []string{"**/tests/**/*.rs"}},
	{"test file", "Java and Kotlin", []string{"**/src/test/**", "*Test.java", "*Tests.java", "*Test.kt", "*Tests.kt"}},
	{"test file", "C#", []string{"*Tests.cs", "*Test.cs"}},
	{"test file", "Ruby", []string{"*_spec.rb", "*_test.rb"}},
	{"snapshot", "", []string{"*.golden", "*.snap", "*.ambr", "*.approved.*", "**/__snapshots__/**",
		"**/__Snapshots__/**", "**/__image_snapshots__/**"}},
}

// globSource turns a pattern into the source of a regular expression over a slash-separated path.
func globSource(p string) string {
	p = strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "./")
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	if strings.HasPrefix(p, "/") {
		p = p[1:]
	} else if !strings.Contains(p, "/") {
		p = "**/" + p
	}
	var b strings.Builder
	braces := 0
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			braces++
			b.WriteString("(?:")
		case c == '}' && braces > 0:
			braces--
			b.WriteString(")")
		case c == ',' && braces > 0:
			b.WriteString("|")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString(strings.Repeat(")", braces))
	return b.String() + "(?:/.*)?$"
}

type matcher struct {
	kind, lang, pattern string
	re, fold            *regexp.Regexp // as written, and ignoring case
}

func compile(rules []fileRule) []matcher {
	var out []matcher
	for _, r := range rules {
		for _, p := range r.patterns {
			src := globSource(p)
			out = append(out, matcher{r.kind, r.lang, p, regexp.MustCompile("^" + src), regexp.MustCompile("(?i)^" + src)})
		}
	}
	return out
}

// match says which kind of protected file the slash path rel is, by its name as written, or "".
func (p *policy) match(rel string) (kind, pattern string) {
	for _, m := range p.files {
		if m.re.MatchString(rel) {
			return m.kind, m.pattern
		}
	}
	return "", ""
}

// classify says which kind of protected file abs is, or "". A name that only matches when case is ignored is
// looked up on disk first: on macOS and Windows `HOOK_TEST.GO` opens hook_test.go, while `Contests.swift` is not
// `*Tests.swift` anywhere.
func (p *policy) classify(abs string) (kind, pattern string) {
	if !p.inside(abs) {
		return "", "" // not this checkout's file
	}
	rel := p.rel(abs)
	if kind, pattern = p.match(rel); kind != "" {
		return kind, pattern
	}
	for _, m := range p.files {
		if m.fold.MatchString(rel) {
			if real := onDisk(p.root, rel); real != rel {
				return p.match(real)
			}
			break
		}
	}
	return "", ""
}

// onDisk spells rel the way the directories under dir spell it, as far as it exists.
func onDisk(dir, rel string) string {
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		entries, err := os.ReadDir(dir)
		if err != nil {
			break
		}
		found := ""
		for _, e := range entries {
			if e.Name() == name {
				found = name
				break
			}
			if found == "" && strings.EqualFold(e.Name(), name) {
				found = e.Name()
			}
		}
		if found == "" {
			break
		}
		parts[i] = found
		dir = filepath.Join(dir, found)
	}
	return strings.Join(parts, "/")
}

// inside reports whether abs is in the checkout.
func (p *policy) inside(abs string) bool {
	if p.root == "" {
		return false
	}
	r, err := filepath.Rel(p.root, abs)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

// rel is abs as a slash path relative to the checkout, or the whole path when it is outside it.
func (p *policy) rel(abs string) string {
	if p.inside(abs) {
		r, _ := filepath.Rel(p.root, abs)
		return filepath.ToSlash(r)
	}
	return filepath.ToSlash(abs)
}

// baseCandidates are the branches a checkout's work is measured against, in order.
var baseCandidates = []string{"origin/HEAD", "origin/main", "origin/master", "main", "master"}

// git runs git in the checkout. ran is false when git could not be started or did not finish, which is not an
// answer; ok is its exit status.
func (p *policy) git(args ...string) (out string, ok, ran bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := proc.Hidden(exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-C", p.root}, args...)...))
	data, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || ctx.Err() != nil) {
		return "", false, false
	}
	return string(data), err == nil, true
}

// base is the commit the branch started from: where HEAD left the default branch, or HEAD itself when that cannot
// be told (no remote, a shallow clone, work on the default branch). "" outside git, before the first commit, or
// when git does not run.
func (p *policy) base() string {
	if p.baseDone {
		return p.baseRev
	}
	p.baseDone = true
	if p.root == "" {
		return ""
	}
	if _, err := os.Lstat(filepath.Join(p.root, ".git")); err != nil {
		return ""
	}
	if _, ok, ran := p.git("rev-parse", "--verify", "-q", "HEAD^{commit}"); !ran || !ok {
		return "" // nothing committed yet, or not a repository git can read
	}
	for _, c := range baseCandidates {
		out, ok, ran := p.git("merge-base", "HEAD", c)
		if !ran {
			return ""
		}
		if ok && strings.TrimSpace(out) != "" {
			p.baseRev = strings.TrimSpace(out)
			return p.baseRev
		}
	}
	p.baseRev = "HEAD"
	return p.baseRev
}

// existing reports whether the file (in the checkout) is one that was there before this branch's work: it is in the
// base commit. Outside git that cannot be told, so a file that is on disk counts. A file added on this branch, or
// not committed yet, is the work in progress and stays free to change.
func (p *policy) existing(abs string) bool {
	if base := p.base(); base != "" {
		// git's paths are case-sensitive even where the disk is not: ask for the file as the disk spells it.
		if _, ok, ran := p.git("cat-file", "-e", base+":"+onDisk(p.root, p.rel(abs))); ran {
			return ok
		}
	}
	_, err := os.Lstat(abs)
	return err == nil
}

// protectedUnder returns one protected file under the directory abs that was there before this branch's work, or "".
func (p *policy) protectedUnder(abs string) string {
	const limit = 20000
	var names []string
	listed := false
	if !p.inside(abs) {
		return ""
	}
	if base := p.base(); base != "" {
		rel := p.rel(abs)
		if rel == "." {
			rel = ""
		}
		if out, ok, ran := p.git("ls-tree", "-r", "--name-only", "-z", base, "--", "./"+rel); ran && ok {
			names, listed = strings.Split(out, "\x00"), true
		}
	}
	if !listed {
		n := 0
		filepath.WalkDir(abs, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if n++; n > limit {
				return filepath.SkipAll
			}
			if d.IsDir() && path != abs && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir // installed packages bring their own tests along
			}
			if !d.IsDir() {
				names = append(names, p.rel(path))
			}
			return nil
		})
	}
	for i, name := range names {
		if i > limit {
			break
		}
		if name == "" {
			continue
		}
		if kind, _ := p.match(name); kind != "" {
			return name
		}
	}
	return ""
}
