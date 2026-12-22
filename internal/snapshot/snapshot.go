// Package snapshot moves a job's source to another machine with git (PLAN phase 4, step 3).
//
// Take, on the submitting machine, records the commit, a bundle of the commits the remote does not have, and a
// binary patch of the work tree against that commit, untracked non-ignored files included. The patch is built in
// a temporary index (GIT_INDEX_FILE), so the user's repository, index and stash are never touched.
//
// Checkout, on the node, keeps one bare repository per source under <home>/repos, fetches the remote only when
// the commit is missing, applies the bundle, adds a detached worktree per job and applies the patch.
package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pack"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// gitEnv keeps git quiet and never interactive: no terminal prompt, no askpass, and Git Credential Manager may use
// stored credentials but never opens a sign-in window (on a node nobody is there to answer it).
func gitEnv(extra ...string) []string {
	return append(append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=",
		"GCM_INTERACTIVE=never", "GCM_GUI_PROMPT=false", "GIT_SSH_COMMAND=ssh -o BatchMode=yes", "LC_ALL=C"), extra...)
}

// stopGrace is how long a checkout's git has to clean up after itself once the checkout is cancelled or out of time.
const stopGrace = 5 * time.Second

// FullBundleMax is the size of a repository's objects up to which a snapshot carries all of its history, so a
// node needs no access to the remote at all.
var FullBundleMax int64 = 32 << 20

// objectBytes is the size of a repository's objects (packed and loose).
func objectBytes(ctx context.Context, root string) int64 {
	out, err := git(ctx, root, gitEnv(), "count-objects", "-v")
	if err != nil {
		return -1
	}
	var total int64
	for _, l := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(l, ": ")
		if ok && (k == "size" || k == "size-pack") {
			var kb int64
			fmt.Sscan(v, &kb)
			total += kb << 10
		}
	}
	return total
}

func git(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	return gitWith(ctx, dir, env, []string{"-c", "core.autocrlf=false", "-c", "core.safecrlf=false"}, args...)
}

// gitOwnEol runs git with the repository's own end-of-line settings (core.autocrlf, .gitattributes), the way the
// user's own git add would: a CRLF work tree of an autocrlf=true clone then stages as the LF it commits.
func gitOwnEol(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	return gitWith(ctx, dir, env, []string{"-c", "core.safecrlf=false"}, args...)
}

func gitWith(ctx context.Context, dir string, env, opts []string, args ...string) ([]byte, error) {
	c := proc.Hidden(exec.CommandContext(ctx, "git", append(append([]string{"-C", dir}, opts...), args...)...))
	c.Env = env
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return out, gitError(args, err, stderr.String())
	}
	return out, nil
}

// gitTree is git for a checkout: when ctx ends, git goes with every process it started (a fetch's upload-pack, its
// ssh), and the checkout does not wait for one that cannot be killed.
func gitTree(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	c := proc.Hidden(exec.Command("git", append([]string{"-C", dir, "-c", "core.autocrlf=false", "-c", "core.safecrlf=false"}, args...)...))
	c.Env = env
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := proc.RunTree(ctx, c, stopGrace)
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctx.Err() != nil { // a git left behind may still write to the buffers
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
	}
	return stdout.Bytes(), gitError(args, err, stderr.String())
}

func gitError(args []string, err error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if len(msg) > 400 {
		msg = msg[:400] + "…"
	}
	return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, msg)
}

// refusedRe matches what git, ssh and HTTP remotes say when this machine may not read a repository or there is none
// at that address. Git's "make sure you have the correct access rights" is left out: it follows every failure over
// ssh, a network that is down included.
var refusedRe = regexp.MustCompile(`(?i)permission denied|access denied|authentication failed|operation not permitted|` +
	`could not read (username|password)|repository .*not found|not appear to be a git repository|returned error: 40[134]`)

// refused reports whether a failed fetch looks like missing access rather than trouble that passes.
func refused(msg string) bool { return refusedRe.MatchString(msg) }

// ErrNotGit means the directory is not in a git work tree with a commit: the job can only run where it is.
var ErrNotGit = errors.New("not in a git repository with a commit")

// Take snapshots the git work tree containing dir and stores its blobs. It returns ErrNotGit outside git.
func Take(dir string, store blob.Store) (*model.Snapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env := gitEnv()
	top, err := git(ctx, dir, env, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, ErrNotGit
	}
	root := strings.TrimSpace(string(top))
	head, err := git(ctx, root, env, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		return nil, ErrNotGit
	}
	snap := &model.Snapshot{Head: strings.TrimSpace(string(head))}
	if abs, err := filepath.Abs(dir); err == nil {
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		realRoot := root
		if r, err := filepath.EvalSymlinks(root); err == nil {
			realRoot = r
		}
		if rel, err := filepath.Rel(realRoot, abs); err == nil && !strings.HasPrefix(rel, "..") {
			snap.Rel = filepath.ToSlash(rel)
		}
	}
	if snap.Rel == "" {
		snap.Rel = "."
	}
	if remote, err := git(ctx, root, env, "config", "--get", "remote.origin.url"); err == nil {
		snap.Remote = withoutCredentials(strings.TrimSpace(string(remote))) // nodes use their own
	}

	tmp, err := os.MkdirTemp("", "daleq-snap-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	// Commits the remote does not have (as far as this clone knows); all of them without a remote.
	onRemote := false
	if snap.Remote != "" {
		if out, err := git(ctx, root, env, "branch", "-r", "--contains", snap.Head); err == nil && len(bytes.TrimSpace(out)) > 0 {
			onRemote = true
		}
	}
	small := objectBytes(ctx, root) >= 0 && objectBytes(ctx, root) <= FullBundleMax
	if !onRemote || small {
		bundle := filepath.Join(tmp, "head.bundle")
		args := []string{"bundle", "create", "-q", bundle, "HEAD"}
		if snap.Remote != "" && !small { // a big repository: only what the remote lacks
			args = append(args, "--not", "--remotes")
		} else {
			snap.Full = true
		}
		if _, err := git(ctx, root, env, args...); err == nil {
			sha, n, err := store.PutFile(bundle)
			if err != nil {
				return nil, err
			}
			snap.Bundle, snap.Size = sha, snap.Size+n
		} else if !strings.Contains(err.Error(), "empty bundle") {
			return nil, err
		}
	}

	// The work tree against HEAD, untracked files included, through a throwaway index.
	ienv := gitEnv("GIT_INDEX_FILE=" + filepath.Join(tmp, "index"))
	if _, err := git(ctx, root, ienv, "read-tree", "HEAD"); err != nil {
		return nil, err
	}
	if _, err := gitOwnEol(ctx, root, ienv, "add", "-A", "--", "."); err != nil {
		return nil, err
	}
	diff := func() ([]byte, error) {
		return git(ctx, root, ienv, "diff", "--cached", "--binary", "--no-ext-diff", "--no-color", "--full-index", "HEAD")
	}
	patch, err := diff()
	if err != nil {
		return nil, err
	}
	// Now and then git stages a CRLF work-tree file of a repository that converts on add as it is (seen on Git for
	// Windows and on macOS, under load; the same add later converts, retrying soon after does not). Where git's own
	// rules convert the file, stage its LF form here instead.
	if paths := crlfAdded(patch); len(paths) > 0 {
		fixed, err := stageLF(ctx, root, ienv, convertingOnAdd(ctx, root, env, paths))
		if err != nil {
			return nil, err
		}
		if len(fixed) > 0 {
			Warnf("snapshot: git staged CRLF for %s although the repository converts line endings on add; staged the LF form",
				strings.Join(fixed, ", "))
			if patch, err = diff(); err != nil {
				return nil, err
			}
		}
	}
	if len(patch) > 0 {
		sha, n, err := store.Put(bytes.NewReader(patch), "")
		if err != nil {
			return nil, err
		}
		snap.Patch, snap.Size = sha, snap.Size+n
	}
	return snap, nil
}

// withoutCredentials drops a user and password (a token) from a URL.
func withoutCredentials(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Host != "" && u.User != nil {
		u.User = nil
		return u.String()
	}
	return remote
}

// Fingerprint is a snapshot's source fingerprint: the commit plus the patch.
func Fingerprint(s *model.Snapshot) string {
	h := sha256.New()
	fmt.Fprintf(h, "head %s\npatch %s\n", s.Head, s.Patch)
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// Fetch gets a blob the node does not have yet.
type Fetch func(sha string) (io.ReadCloser, error)

// Key names the source a snapshot comes from: its repository cache, and its build folder, are kept by it.
func Key(s *model.Snapshot) string {
	key := s.Remote
	if key == "" {
		key = "bundle:" + s.Head // no remote: a repository per root commit would be nicer; this is safe
		if s.Bundle != "" {
			key = "bundle-repo"
		}
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// Checkout materialises a snapshot for a job on this node and returns the job's working directory. home is the
// node's daleq home; logf notes what it does in the job's output.
// access, when set, is told whether this node could fetch the snapshot's remote, each time it tries.
// ctx is the only limit on a fetch: catching up with a remote on a slow share can take many minutes, and git starts
// over after a fetch that was stopped.
func Checkout(ctx context.Context, home, jobID string, s *model.Snapshot, store blob.Store, fetch Fetch, logf func(string, ...any),
	access func(remote string, ok bool)) (string, error) {
	if err := Validate(s); err != nil {
		return "", err
	}
	git := gitTree // nothing a checkout runs outlives it
	repo := filepath.Join(home, "repos", Key(s)+".git")
	env := gitEnv("GIT_ALLOW_PROTOCOL=" + allowProtocols)
	if _, err := os.Stat(repo); err != nil {
		if err := os.MkdirAll(filepath.Dir(repo), 0o700); err != nil {
			return "", err
		}
		if _, err := git(ctx, filepath.Dir(repo), env, "init", "-q", "--bare", repo); err != nil {
			return "", err
		}
	}
	have := func() bool {
		_, err := git(ctx, repo, env, "cat-file", "-e", s.Head+"^{commit}")
		return err == nil
	}
	fetchRemote := func() error {
		began := time.Now()
		if ctx.Err() == nil {
			logf("fetching %s", s.Remote)
		}
		_, err := git(ctx, repo, env, "fetch", "-q", "--", s.Remote, "+refs/heads/*:refs/remotes/origin/*")
		if err != nil && errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("cancelled while fetching %s", s.Remote) // says nothing about the remote
		}
		if access != nil {
			access(s.Remote, err == nil)
		}
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return fmt.Errorf("fetching %s timed out after %s (the remote is slow or does not answer)", s.Remote, time.Since(began).Round(time.Second))
		case refused(err.Error()):
			return fmt.Errorf("could not fetch %s on this node (no access? give it credentials, or submit with --here): %w", s.Remote, err)
		}
		return fmt.Errorf("could not fetch %s on this node: %w", s.Remote, err)
	}
	if s.Bundle != "" && !have() {
		path, err := ensureBlob(store, fetch, s.Bundle)
		if err != nil {
			return "", fmt.Errorf("bundle: %w", err)
		}
		// A small repository's bundle has all of its history; a big one's builds on remote commits.
		if _, err := git(ctx, repo, env, "fetch", "-q", "--", path, "HEAD:refs/daleq/"+jobID); err != nil {
			if s.Remote == "" {
				return "", err
			}
			if ferr := fetchRemote(); ferr != nil {
				return "", ferr
			}
			if _, err := git(ctx, repo, env, "fetch", "-q", "--", path, "HEAD:refs/daleq/"+jobID); err != nil {
				return "", err
			}
		}
	}
	if !have() && s.Remote != "" {
		if err := fetchRemote(); err != nil {
			return "", err
		}
	}
	if !have() {
		return "", fmt.Errorf("commit %s is not in the remote or the bundle (push it, or submit with --here)", short(s.Head))
	}
	wt := filepath.Join(home, "work", jobID)
	os.RemoveAll(wt)
	if _, err := git(ctx, repo, env, "worktree", "add", "-q", "--detach", "--force", "--", wt, s.Head); err != nil {
		return "", err
	}
	if s.Patch != "" {
		path, err := ensureBlob(store, fetch, s.Patch)
		if err != nil {
			return "", fmt.Errorf("patch: %w", err)
		}
		if _, err := git(ctx, wt, env, "apply", "--binary", "--whitespace=nowarn", "--", path); err != nil {
			return "", err
		}
	}
	logf("checked out %s%s in %s", short(s.Head), map[bool]string{true: " + local changes", false: ""}[s.Patch != ""], wt)
	return filepath.Join(wt, filepath.FromSlash(s.Rel)), nil
}

// allowProtocols are the transports a node's git may use for a snapshot (GIT_ALLOW_PROTOCOL): no ext::, fd:: or
// other remote helpers that run commands.
const allowProtocols = "file:git:http:https:ssh"

var (
	hexHead   = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	urlRemote = regexp.MustCompile(`^(?i)(https?|ssh|git|file)://[^\s]+$`)
	scpRemote = regexp.MustCompile(`^([A-Za-z0-9._-]+@)?[A-Za-z0-9.-]+:[^\s]*$`) // [user@]host:path
)

// Validate checks a snapshot that came from another machine before any of it reaches git on this one: Head is a
// full hex object id, Rel a relative path that stays inside the work tree on every OS, and Remote a URL with an
// allowed scheme (https, http, ssh, git, file), an scp-like [user@]host:path or an absolute local path. Nothing
// may start with "-", so no field is read as a git option.
func Validate(s *model.Snapshot) error {
	if s == nil {
		return errors.New("no snapshot")
	}
	if !hexHead.MatchString(s.Head) {
		return fmt.Errorf("snapshot head %q is not a commit id", s.Head)
	}
	if s.Rel == "" || pack.CheckRel(s.Rel) != nil {
		return fmt.Errorf("snapshot directory %q is not inside the repository", s.Rel)
	}
	if s.Remote != "" && !remoteOK(s.Remote) {
		return fmt.Errorf("snapshot remote %q is not an allowed git URL (https, ssh, git, file, host:path or a path)", s.Remote)
	}
	return nil
}

func remoteOK(r string) bool {
	if strings.HasPrefix(r, "-") || strings.Contains(r, "::") || strings.ContainsAny(r, "\x00\n\r") {
		return false
	}
	if strings.Contains(r, "://") {
		return urlRemote.MatchString(r)
	}
	if filepath.IsAbs(r) || strings.HasPrefix(r, "/") {
		return true // a repository on a local or mounted disk
	}
	// scp-like only when no slash comes before the colon (git's own rule); a Windows drive is a path, above.
	i := strings.IndexByte(r, ':')
	return i > 1 && !strings.ContainsAny(r[:i], "/\\") && scpRemote.MatchString(r)
}

// Remove deletes a job's worktree (the repository cache stays).
func Remove(home, jobID string) {
	wt := filepath.Join(home, "work", jobID)
	if _, err := os.Stat(wt); err != nil {
		return
	}
	os.RemoveAll(wt)
	repos, _ := filepath.Glob(filepath.Join(home, "repos", "*.git"))
	for _, r := range repos {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = git(ctx, r, gitEnv(), "worktree", "prune")
		_, _ = git(ctx, r, gitEnv(), "update-ref", "-d", "refs/daleq/"+jobID)
		cancel()
	}
}

func ensureBlob(store blob.Store, fetch Fetch, sha string) (string, error) {
	if store.Has(sha) {
		return store.Path(sha), nil
	}
	if fetch == nil {
		return "", fmt.Errorf("blob %s is not here and cannot be fetched", short(sha))
	}
	rc, err := fetch(sha)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	if _, _, err := store.Put(rc, sha); err != nil {
		return "", err
	}
	return store.Path(sha), nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// Warnf reports something a submitter should know about its snapshot (on stderr by default).
var Warnf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, "daleq: "+format+"\n", args...) }

// crlfAdded lists the files of a patch that gain lines ending in CR.
func crlfAdded(patch []byte) []string {
	var out []string
	file, seen := "", map[string]bool{}
	for _, l := range bytes.Split(patch, []byte("\n")) {
		switch {
		case bytes.HasPrefix(l, []byte("diff --git ")):
			if i := bytes.LastIndex(l, []byte(" b/")); i >= 0 {
				file = string(l[i+3:])
			}
		case bytes.HasPrefix(l, []byte("+")) && !bytes.HasPrefix(l, []byte("+++")) && bytes.HasSuffix(l, []byte("\r")):
			if file != "" && !seen[file] {
				seen[file] = true
				out = append(out, file)
			}
		}
	}
	return out
}

// convertingOnAdd lists the paths whose CRLF git turns into LF when it adds them: those with a text attribute set
// (or auto), or with none while core.autocrlf is true or input; never -text.
func convertingOnAdd(ctx context.Context, root string, env []string, paths []string) []string {
	autocrlf := false
	if out, err := gitOwnEol(ctx, root, env, "config", "--get", "core.autocrlf"); err == nil {
		v := strings.ToLower(strings.TrimSpace(string(out)))
		autocrlf = v == "true" || v == "input"
	}
	out, err := gitOwnEol(ctx, root, env, append([]string{"check-attr", "text", "--"}, paths...)...)
	if err != nil {
		return nil
	}
	var conv []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		i := strings.LastIndex(l, ": text: ")
		if i < 0 {
			continue
		}
		path, v := l[:i], l[i+len(": text: "):]
		if v == "set" || v == "auto" || (v == "unspecified" && autocrlf) {
			conv = append(conv, path)
		}
	}
	return conv
}

// stageLF puts the LF form of each path's work-tree file into the index of ienv, as git's conversion on add would,
// unless the file is not text (has a NUL or a lone CR) or HEAD already has it with CRs (git keeps those as they are).
// It returns the paths it staged.
func stageLF(ctx context.Context, root string, ienv []string, paths []string) ([]string, error) {
	var done []string
	for _, p := range paths {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil || bytes.IndexByte(data, 0) >= 0 || !bytes.Contains(data, []byte("\r\n")) {
			continue
		}
		lf := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		if bytes.IndexByte(lf, '\r') >= 0 {
			continue // a lone CR: git leaves such a file alone
		}
		if head, err := git(ctx, root, ienv, "cat-file", "-p", "HEAD:"+p); err == nil && bytes.IndexByte(head, '\r') >= 0 {
			continue
		}
		ls, err := git(ctx, root, ienv, "ls-files", "-s", "--", p)
		mode, _, _ := strings.Cut(strings.TrimSpace(string(ls)), " ")
		if err != nil || mode == "" {
			continue
		}
		c := proc.Hidden(exec.CommandContext(ctx, "git", "-C", root, "-c", "core.autocrlf=false", "hash-object", "-w", "--stdin"))
		c.Env, c.Stdin = ienv, bytes.NewReader(lf)
		sha, err := c.Output()
		if err != nil {
			return done, fmt.Errorf("git hash-object: %v", err)
		}
		if _, err := git(ctx, root, ienv, "update-index", "--cacheinfo", mode+","+strings.TrimSpace(string(sha))+","+p); err != nil {
			return done, err
		}
		done = append(done, p)
	}
	return done, nil
}
