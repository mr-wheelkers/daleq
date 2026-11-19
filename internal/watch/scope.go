package watch

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// Scope says whose jobs a watcher reports. A job is in scope when either part matches: it carries the watcher's
// session id, or it was submitted on this machine in the watcher's checkout. Both are needed in a Claude Code
// session: the id a job carries is the one its submitter saw (the Bash tool's changes on /clear, the MCP server
// keeps the one it started with), and a watcher keeps the one it started with, if it got one at all.
type Scope struct {
	All     bool   // every job the daemon has
	Session string // jobs submitted with this session id ("" = this part matches nothing)
	Dir     string // jobs submitted in this checkout, or under this directory outside git ("" = matches nothing)
	Host    string // this machine: a directory is only compared for jobs submitted here

	root, realRoot string // Dir's checkout top (or Dir itself outside git), as given and with links resolved
	checkout       bool   // root is a checkout top, not a plain directory
	memo           map[string]bool
}

// ScopeFor is a scope of a session, a directory, or both. The directory part is the checkout holding dir: jobs of
// a checkout nested in it (an agent worktree under .claude/worktrees/) belong to that one, not to this.
func ScopeFor(session, dir string) *Scope {
	s := &Scope{Session: session, Dir: dir, memo: map[string]bool{}}
	s.Host, _ = os.Hostname()
	if dir == "" {
		return s
	}
	s.root = filepath.Clean(dir)
	if top := checkoutTop(s.root); top != "" {
		s.root, s.checkout = top, true
	}
	s.realRoot = s.root
	if real, err := filepath.EvalSymlinks(s.root); err == nil {
		s.realRoot = real
	}
	return s
}

// Describe says what the scope covers, for people.
func (s *Scope) Describe() string {
	var parts []string
	if s.All {
		return "every job"
	}
	if s.Session != "" {
		parts = append(parts, "jobs of session "+s.Session)
	}
	if s.root != "" {
		what := "under "
		if s.checkout {
			what = "in the checkout "
		}
		parts = append(parts, "jobs submitted "+what+s.root)
	}
	if len(parts) == 0 {
		return "no jobs"
	}
	return strings.Join(parts, " and ")
}

// Match reports whether the job of request r is in scope.
func (s *Scope) Match(r model.Request) bool {
	if s.All {
		return true
	}
	if s.Session != "" && r.Session == s.Session {
		return true
	}
	if s.root == "" || r.Cwd == "" || (r.OriginHost != "" && s.Host != "" && !sameHost(r.OriginHost, s.Host)) {
		return false
	}
	in, known := s.memo[r.Cwd]
	if !known {
		in = s.holds(filepath.Clean(r.Cwd))
		if len(s.memo) < 4096 {
			s.memo[r.Cwd] = in
		}
	}
	return in
}

// holds reports whether dir belongs to the scope's directory: to the same checkout, or, when the scope is a plain
// directory, anywhere under it.
func (s *Scope) holds(dir string) bool {
	for _, root := range []string{s.root, s.realRoot} {
		if s.inRoot(dir, root) {
			return true
		}
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
		return s.inRoot(real, s.realRoot)
	}
	return false
}

func (s *Scope) inRoot(dir, root string) bool {
	if !s.checkout {
		return inside(dir, root)
	}
	return samePath(checkoutTop(dir), root)
}

// checkoutTop is the nearest directory at or above dir that has a .git (a directory, or the file of a linked
// worktree or submodule), or "". A directory that no longer exists counts for its path alone.
func checkoutTop(dir string) string {
	for cur := dir; ; cur = filepath.Dir(cur) {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		if filepath.Dir(cur) == cur {
			return ""
		}
	}
}

func inside(dir, root string) bool {
	if runtime.GOOS == "windows" {
		dir, root = strings.ToLower(dir), strings.ToLower(root)
	}
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// sameHost compares hostnames the way the daemon does: without the domain, ignoring case.
func sameHost(a, b string) bool {
	short := func(h string) string {
		h = strings.ToLower(h)
		if i := strings.IndexByte(h, '.'); i > 0 {
			h = h[:i]
		}
		return h
	}
	return short(a) == short(b)
}
