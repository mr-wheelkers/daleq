// Package project applies a repository's .daleq.toml to a job before it is submitted: the environment its commands
// need, the tools they require, its named tasks and the submit options it usually wants. It runs in the client, so the daemon sees an ordinary request and
// reuse keeps working on the expanded values.
package project

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/capability"
	"github.com/mr-wheelkers/daleq/internal/fingerprint"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/probe"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/tomlite"
)

const (
	// File is the committed project config, read from the checkout the job runs in.
	File = ".daleq.toml"
	// LocalFile holds one machine's overrides. It is gitignored, so worktrees don't have it: it is read from the
	// main checkout.
	LocalFile = ".daleq.local.toml"
)

// Applied says what the project config did to a request.
type Applied struct {
	Env       []string // names of the variables it set, sorted (never values)
	Overrides []string // those of Env already set in the submitter's environment, which the job would have inherited
	Needs     []string // the tool requirements it added ([requires] and the task's needs)
	Task      string   // the task it ran, when the request named one
	Pinned    bool     // it pinned the job to this machine, because a value only makes sense here
	Ignored   []string // keys this daleq does not know (a newer one wrote them, or a typo): skipped, not fatal
	ReuseOn   []string // the task's reuse_on, when it narrowed the request's key: the caller did not ask for it, so it is told
}

// Task is a named command of the project: `daleq run NAME`, or task over MCP.
type Task struct {
	Name        string   `json:"name"`
	Cmd         string   `json:"cmd"`
	Dir         string   `json:"dir,omitempty"` // relative to the checkout's root (default: the root)
	Description string   `json:"description,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	Weight      int      `json:"weight,omitempty"`
	Timeout     int      `json:"timeout,omitempty"`
	IdleTimeout *int     `json:"idle_timeout,omitempty"`
	FailOn      string   `json:"fail_on,omitempty"`
	ReadyOn     string   `json:"ready_on,omitempty"`
	Needs       []string `json:"needs,omitempty"`
	Locks       []string `json:"locks,omitempty"`
	Resources   []string `json:"resources,omitempty"` // pool slots the task needs: "watch", "sim:2"
	Outputs     []string `json:"outputs,omitempty"`
	ReuseOn     []string `json:"reuse_on,omitempty"` // globs of the files its result depends on (default: the whole tree)

	// Ready probes, beside ReadyOn: see model.Request.
	ReadyHTTP string `json:"ready_http,omitempty"`
	ReadyTCP  string `json:"ready_tcp,omitempty"`
	ReadyCmd  string `json:"ready_cmd,omitempty"`

	env   map[string]variable
	local bool // something in it came from the machine's own file
}

type variable struct {
	value string
	local bool // names something on this machine: from the local file, or built on {{root}} or {{main}}
}

type config struct {
	env         map[string]variable
	requires    map[string]string // tool → need, e.g. go → "go>=1.23"
	tasks       map[string]*Task
	kind        model.Kind
	weight      int
	timeout     int
	idleTimeout *int
	keepAwake   *bool
	verify      []string // [verify] tasks: what the Stop hook checks before an agent may stop (see verify.go)
	privileged  []string // variables the local file set that a committed file may not (see refused)
	ignored     []string // unknown keys, "file: key", skipped so an older daleq still runs a newer file
}

// load reads the project config of the checkout holding dir. root is "" when there is none.
func load(dir string) (cfg *config, root string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, "", nil
	}
	root, main := locate(dir)
	if root == "" {
		return nil, "", nil
	}
	cfg = &config{env: map[string]variable{}, requires: map[string]string{}, tasks: map[string]*Task{}}
	if err := cfg.read(filepath.Join(root, File), root, main, false); err != nil {
		return nil, root, err
	}
	localPath := filepath.Join(main, LocalFile)
	if err := cfg.read(localPath, root, main, true); err != nil {
		return nil, root, err
	}
	if len(cfg.privileged) > 0 {
		if err := ownedByUser(localPath, main, cfg.privileged); err != nil {
			return nil, root, err
		}
	}
	for name, t := range cfg.tasks {
		if t.Cmd == "" {
			return nil, root, fmt.Errorf("%s: task %s has no cmd", File, name)
		}
	}
	return cfg, root, nil
}

// Tasks lists the project's tasks for the checkout holding dir, sorted by name.
func Tasks(dir string) ([]Task, error) {
	cfg, _, err := load(dir)
	if cfg == nil {
		return nil, err
	}
	out := make([]Task, 0, len(cfg.tasks))
	for _, t := range cfg.tasks {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// errUnknown marks a key this daleq does not know. It is skipped with a warning, not an error: a .daleq.toml
// written for a newer daleq (a new table or field) must not stop an older one from running anything in the checkout.
var errUnknown = errors.New("unknown key")

// Apply fills r from the project config of r.Cwd. What the request sets itself always wins. When r names a Task,
// the task's command (with r.Cmd appended as extra arguments) runs in the task's directory.
func Apply(r *model.Request) (Applied, error) {
	var out Applied
	cfg, root, err := load(r.Cwd)
	if err != nil {
		return out, err
	}
	if cfg == nil {
		if r.Task != "" {
			return out, fmt.Errorf("task %s: no %s here (%s)", r.Task, File, r.Cwd)
		}
		return out, nil
	}
	out.Ignored = cfg.ignored
	local := false
	own := capability.NeedNames(r.Needs) // the request's own needs win over the project's, tool by tool
	if r.Task != "" {
		t, ok := cfg.tasks[r.Task]
		if !ok {
			return out, fmt.Errorf("no task %q in %s (%s)", r.Task, File, taskNames(cfg))
		}
		out.Task = t.Name
		local = local || t.local
		if r.Cmd != "" {
			r.Cmd = t.Cmd + " " + r.Cmd
		} else {
			r.Cmd = t.Cmd
		}
		r.Cwd = filepath.Join(root, filepath.FromSlash(t.Dir))
		if r.Label == "" {
			r.Label = t.Name
		}
		if r.Kind == "" {
			r.Kind = model.Kind(t.Kind)
		}
		if r.Weight == 0 {
			r.Weight = t.Weight
		}
		if r.TimeoutSec == 0 {
			r.TimeoutSec = t.Timeout
		}
		if r.IdleTimeoutSec == nil {
			r.IdleTimeoutSec = t.IdleTimeout
		}
		if r.FailOn == "" {
			r.FailOn = t.FailOn
		}
		if r.ReadyOn == "" {
			r.ReadyOn = t.ReadyOn
		}
		if r.ReadyHTTP == "" {
			r.ReadyHTTP = t.ReadyHTTP
		}
		if r.ReadyTCP == "" {
			r.ReadyTCP = t.ReadyTCP
		}
		if r.ReadyCmd == "" {
			r.ReadyCmd = t.ReadyCmd
		}
		if len(r.Outputs) == 0 {
			r.Outputs = t.Outputs
		}
		if len(r.ReuseOn) == 0 {
			r.ReuseOn, out.ReuseOn = t.ReuseOn, t.ReuseOn
		}
		for _, rs := range t.Resources {
			name, n, _ := ParseResource(rs) // checked when the file was read
			if r.Resources == nil {
				r.Resources = map[string]int{}
			}
			if _, set := r.Resources[name]; !set { // the request's own count of a pool wins
				r.Resources[name] = n
			}
		}
		for _, l := range t.Locks {
			if !hasLock(r.Locks, l) {
				r.Locks = append(r.Locks, model.Lock{Name: l})
			}
		}
		names := make([]string, 0, len(t.env))
		for k := range t.env {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			if _, set := r.Env[k]; set {
				continue
			}
			if r.Env == nil {
				r.Env = map[string]string{}
			}
			r.Env[k] = t.env[k].value
			out.Env = append(out.Env, k)
			if _, inherited := os.LookupEnv(k); inherited {
				out.Overrides = append(out.Overrides, k)
			}
			local = local || t.env[k].local
		}
		for _, n := range t.Needs {
			out.Needs = addNeed(r, own, n, out.Needs)
		}
	}
	// [requires] holds for the project's tasks, and for a command that runs one of those tools itself (go test,
	// python3 -m pytest, cd web && npm test): `git status` or a poll need not wait for python.
	tools := make([]string, 0, len(cfg.requires))
	for k := range cfg.requires {
		tools = append(tools, k)
	}
	sort.Strings(tools)
	programs := Programs(r.Cmd)
	for _, k := range tools {
		if r.Task != "" || programs[k] {
			out.Needs = addNeed(r, own, cfg.requires[k], out.Needs)
		}
	}

	if r.Kind == "" {
		r.Kind = cfg.kind
	}
	if r.Weight == 0 {
		r.Weight = cfg.weight
	}
	if r.TimeoutSec == 0 && (!r.HasReadyCheck() || r.CheckInSec != nil) {
		// Not for a server: without a timeout of its own it runs while it is needed (daleq asks; see check-ins).
		r.TimeoutSec = cfg.timeout
	}
	if r.IdleTimeoutSec == nil {
		r.IdleTimeoutSec = cfg.idleTimeout
	}
	if r.KeepAwake == nil {
		r.KeepAwake = cfg.keepAwake
	}

	for k, v := range cfg.env {
		if _, set := r.Env[k]; set {
			continue
		}
		if r.Env == nil {
			r.Env = map[string]string{}
		}
		r.Env[k] = v.value
		out.Env = append(out.Env, k)
		if _, inherited := os.LookupEnv(k); inherited {
			out.Overrides = append(out.Overrides, k)
		}
		local = local || v.local
	}
	sort.Strings(out.Env)
	sort.Strings(out.Overrides)
	// A path on this machine would be wrong on another one. An explicit --node or --os is the caller's decision.
	if local && !r.Here && r.Node == "" && r.OS == "" {
		r.Here = true
		out.Pinned = true
	}
	return out, nil
}

// addNeed adds a need to r unless the request itself (own) asks for that tool: what the request says wins.
func addNeed(r *model.Request, own []string, need string, added []string) []string {
	n, err := capability.ParseNeed(need)
	if err != nil {
		return added // checked when the file was read
	}
	for _, name := range own {
		if name == n.Name {
			return added
		}
	}
	for _, have := range r.Needs {
		if have == need {
			return added
		}
	}
	r.Needs = append(r.Needs, need)
	return append(added, need)
}

// programAlias maps the names commands use to catalog names.
var programAlias = map[string]string{"python": "python3", "py": "python3", "npm": "node", "npx": "node",
	"gofmt": "go", "javac": "java", "xcodebuild": "xcode", "xcrun": "xcode"}

var shellSplit = regexp.MustCompile(`&&|\|\||[;|&()\n]`)

// Programs returns the catalog names of the programs a shell command runs at the start of each of its simple
// commands: "cd web && npm test" → node; "FOO=1 python -m pytest" → python3. A rough reading, never a parser.
func Programs(cmd string) map[string]bool {
	out := map[string]bool{}
	cmd = quoted.ReplaceAllString(cmd, `""`) // what sh -c '…' or docker run … '…' runs is not this machine's program
	for _, part := range shellSplit.Split(cmd, -1) {
		for _, w := range strings.Fields(part) {
			if strings.Contains(w, "=") && !strings.HasPrefix(w, "=") { // VAR=value before the program
				continue
			}
			if w == "exec" || w == "time" || w == "env" || w == "sudo" || w == "command" {
				continue
			}
			name := strings.ToLower(filepath.Base(strings.Trim(w, `"'`)))
			name = strings.TrimSuffix(strings.TrimSuffix(name, ".exe"), ".cmd")
			if a, ok := programAlias[name]; ok {
				name = a
			}
			if m := pyVer.FindStringSubmatch(name); m != nil { // python3.12
				name = "python3"
			}
			out[name] = true
			break
		}
	}
	return out
}

var (
	pyVer  = regexp.MustCompile(`^python3\.\d+$`)
	quoted = regexp.MustCompile(`'[^']*'|"(?:[^"\\]|\\.)*"`)
)

// ParseResource reads a pool request: "watch" (one slot) or "sim:2".
func ParseResource(s string) (pool string, n int, err error) {
	pool, count, _ := strings.Cut(strings.TrimSpace(s), ":")
	n = 1
	if count != "" {
		if n, err = strconv.Atoi(count); err != nil || n < 1 {
			return "", 0, fmt.Errorf("a resource is POOL or POOL:N, not %q", s)
		}
	}
	if pool == "" {
		return "", 0, fmt.Errorf("a resource is POOL or POOL:N, not %q", s)
	}
	return pool, n, nil
}

func hasLock(locks []model.Lock, name string) bool {
	for _, l := range locks {
		if l.Name == name {
			return true
		}
	}
	return false
}

func taskNames(c *config) string {
	if len(c.tasks) == 0 {
		return "it has none"
	}
	names := make([]string, 0, len(c.tasks))
	for n := range c.tasks {
		names = append(names, n)
	}
	sort.Strings(names)
	return "tasks: " + strings.Join(names, ", ")
}

// locate finds the checkout holding dir and its main checkout (the same directory unless dir is in a linked
// worktree). Outside git, the nearest directory with a .daleq.toml is both. Empty when there is neither.
func locate(dir string) (root, main string) {
	fallback := ""
	for cur := dir; ; cur = filepath.Dir(cur) {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return cur, mainCheckout(cur)
		}
		if _, err := os.Stat(filepath.Join(cur, File)); err == nil && fallback == "" {
			fallback = cur
		}
		if filepath.Dir(cur) == cur {
			return fallback, fallback
		}
	}
}

// mainCheckout follows a linked worktree's .git file (gitdir: <main>/.git/worktrees/<name>, which has a commondir
// file) to the main checkout. It reads the files instead of running git: this happens on every submit.
func mainCheckout(root string) string {
	data, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return root // .git is a directory: this is the main checkout
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(root, gitdir)
	}
	raw, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		return root // a submodule: its .git file has no commondir
	}
	common := strings.TrimSpace(string(raw))
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitdir, common)
	}
	common = filepath.Clean(common)
	if filepath.Base(common) != ".git" {
		return root // worktrees of a bare repository have no main checkout
	}
	return filepath.Dir(common)
}

var (
	envName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	taskName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	bareVer  = regexp.MustCompile(`^[0-9][0-9.]*$`)
)

func (c *config) read(path, root, main string, local bool) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	values, err := tomlite.Parse(string(data))
	if err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys) // the same broken file reports the same error
	for _, k := range keys {
		if err := c.set(k, values[k], root, main, local); errors.Is(err, errUnknown) {
			c.ignored = append(c.ignored, filepath.Base(path)+": "+k)
		} else if err != nil {
			return fmt.Errorf("%s: %v", path, err)
		}
	}
	return nil
}

func (c *config) set(key string, v tomlite.Value, root, main string, local bool) error {
	if rest, ok := strings.CutPrefix(key, "tasks."); ok {
		return c.setTask(rest, v, root, main, local)
	}
	if tool, ok := strings.CutPrefix(key, "requires."); ok {
		if _, known := capability.Lookup(tool); !known {
			return fmt.Errorf("%w %s: daleq can only check the tools in its catalog (%s); "+
				"name others in a task's needs, matched against node tags", errUnknown, key, strings.Join(capability.Names(), ", "))
		}
		need, err := requirement(tool, v)
		if err != nil {
			return fmt.Errorf("%s: %v", key, err)
		}
		c.requires[tool] = need
		return nil
	}
	if strings.HasPrefix(key, "guard.") {
		return checkGuardKey(key, v) // applied by the hook (guard.go), not by a submit
	}
	if name, ok := strings.CutPrefix(key, "env."); ok {
		if !envName.MatchString(name) {
			return fmt.Errorf("%q is not a variable name", name)
		}
		if why := refused(name); why != "" {
			if !local {
				return fmt.Errorf("%s cannot be set by a committed %s: %s, so the repository would choose what "+
					"every job runs. To set it on purpose, put it in %s, or pass it with the job "+
					"(--env %s=…, or env over MCP)", name, File, why, filepath.Join(main, LocalFile), name)
			}
			c.privileged = append(c.privileged, name)
		}
		s, ok := v.String()
		if !ok {
			return fmt.Errorf("%s must be a string", key)
		}
		value, machine, err := expand(s, root, main)
		if err != nil {
			return fmt.Errorf("%s: %v", key, err)
		}
		c.env[name] = variable{value: value, local: local || machine}
		return nil
	}
	n, isInt := v.Int()
	wantInt := func(minimum int) error {
		if !isInt || n < minimum {
			return fmt.Errorf("%s must be a whole number of at least %d", key, minimum)
		}
		return nil
	}
	switch key {
	case "verify.tasks":
		return c.setVerify(v)
	case "defaults.kind":
		s, _ := v.String()
		if s != string(model.CPU) && s != string(model.IO) {
			return fmt.Errorf("%s must be \"cpu\" or \"io\"", key)
		}
		c.kind = model.Kind(s)
	case "defaults.weight":
		if err := wantInt(1); err != nil {
			return err
		}
		c.weight = n
	case "defaults.timeout":
		if err := wantInt(1); err != nil {
			return err
		}
		c.timeout = n
	case "defaults.idle_timeout":
		if err := wantInt(0); err != nil {
			return err
		}
		c.idleTimeout = &n
	case "defaults.keep_awake":
		b, ok := v.Bool()
		if !ok {
			return fmt.Errorf("%s must be true or false", key)
		}
		c.keepAwake = &b
	default:
		return fmt.Errorf("%w %s (expected [env], [requires], [tasks.NAME], [guard], verify.tasks or defaults.kind, weight, timeout, idle_timeout, keep_awake)", errUnknown, key)
	}
	return nil
}

// ownedByUser checks that the local file, which sets names, is the user's own and not part of the repository. In a
// git checkout it must not be tracked: a committed .daleq.local.toml is the repository speaking, like .daleq.toml.
// git only runs when the file sets such a variable, so ordinary submits stay free of it.
func ownedByUser(path, main string, names []string) error {
	if _, err := os.Lstat(filepath.Join(main, ".git")); err != nil {
		return nil // not a git checkout: nothing to have committed it
	}
	sort.Strings(names)
	list := strings.Join(names, ", ")
	cmd := proc.Hidden(exec.Command("git", "-c", "core.fsmonitor=false", "-C", main, "ls-files", "-z", "--", LocalFile))
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%s sets %s, but daleq could not check with git that the file is not committed (%v); "+
			"pass the variables with the job instead (--env, or env over MCP)", path, list, err)
	}
	if len(out) > 0 {
		return fmt.Errorf("%s sets %s, but git tracks the file (it is committed or staged), so it is treated like %s, "+
			"which cannot set these. Untrack it (git rm --cached %s) and gitignore it, or pass the variables with "+
			"the job (--env, or env over MCP)", path, list, File, LocalFile)
	}
	return nil
}

// expand replaces {{root}} and {{main}}. The braces keep shell syntax ($X, ${X}, $(cmd)) out of it, on every shell.
func expand(s, root, main string) (value string, machine bool, err error) {
	machine = strings.Contains(s, "{{root}}") || strings.Contains(s, "{{main}}")
	rest := strings.NewReplacer("{{root}}", "", "{{main}}", "").Replace(s)
	if strings.Contains(rest, "{{") {
		return "", false, fmt.Errorf("only {{root}} and {{main}} can be used in %q", s)
	}
	return strings.NewReplacer("{{root}}", root, "{{main}}", main).Replace(s), machine, nil
}

// requirement turns `go = ">=1.23"` into the need "go>=1.23". A bare version means that version line ("3.12" is
// any 3.12.x), and "" means any version.
func requirement(tool string, v tomlite.Value) (string, error) {
	s, ok := v.String()
	if !ok {
		return "", fmt.Errorf("must be a string, e.g. \">=1.23\" or \"\" for any version")
	}
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		s = tool
	case bareVer.MatchString(s):
		s = tool + "=" + s
	default:
		s = tool + s
	}
	if _, err := capability.ParseNeed(s); err != nil {
		return "", err
	}
	return s, nil
}

// setTask reads one key of [tasks.NAME]: "NAME.field" or "NAME.env.VAR".
func (c *config) setTask(rest string, v tomlite.Value, root, main string, local bool) error {
	name, field, ok := strings.Cut(rest, ".")
	if !ok || !taskName.MatchString(name) {
		return fmt.Errorf("tasks.%s: use [tasks.NAME] with a name of letters, digits, - and _", rest)
	}
	t := c.tasks[name]
	if t == nil {
		t = &Task{Name: name, env: map[string]variable{}}
		c.tasks[name] = t
	}
	t.local = t.local || local
	key := "tasks." + rest
	str := func() (string, error) {
		s, ok := v.String()
		if !ok {
			return "", fmt.Errorf("%s must be a string", key)
		}
		return s, nil
	}
	list := func() ([]string, error) {
		l, ok := v.Strings()
		if !ok {
			return nil, fmt.Errorf("%s must be a string or an array of strings", key)
		}
		return l, nil
	}
	num := func(minimum int) (int, error) {
		n, ok := v.Int()
		if !ok || n < minimum {
			return 0, fmt.Errorf("%s must be a whole number of at least %d", key, minimum)
		}
		return n, nil
	}
	var err error
	if vn, ok := strings.CutPrefix(field, "env."); ok {
		if !envName.MatchString(vn) {
			return fmt.Errorf("%q is not a variable name", vn)
		}
		if why := refused(vn); why != "" {
			if !local {
				return fmt.Errorf("%s cannot be set by a committed %s: %s, so the repository would choose what "+
					"every job runs. To set it on purpose, put it in %s, or pass it with the job "+
					"(--env %s=…, or env over MCP)", vn, File, why, filepath.Join(main, LocalFile), vn)
			}
			c.privileged = append(c.privileged, vn)
		}
		s, err := str()
		if err != nil {
			return err
		}
		value, machine, err := expand(s, root, main)
		if err != nil {
			return fmt.Errorf("%s: %v", key, err)
		}
		t.env[vn] = variable{value: value, local: local || machine}
		return nil
	}
	switch field {
	case "cmd":
		t.Cmd, err = str()
	case "description":
		t.Description, err = str()
	case "dir":
		var d string
		if d, err = str(); err == nil {
			d = filepath.ToSlash(filepath.Clean(filepath.FromSlash(d)))
			if filepath.IsAbs(d) || d == ".." || strings.HasPrefix(d, "../") {
				return fmt.Errorf("%s must be a directory inside the checkout", key)
			}
			if d == "." {
				d = ""
			}
			t.Dir = d
		}
	case "kind":
		if t.Kind, err = str(); err == nil && t.Kind != string(model.CPU) && t.Kind != string(model.IO) {
			return fmt.Errorf("%s must be \"cpu\" or \"io\"", key)
		}
	case "weight":
		t.Weight, err = num(1)
	case "timeout":
		t.Timeout, err = num(1)
	case "idle_timeout":
		var n int
		if n, err = num(0); err == nil {
			t.IdleTimeout = &n
		}
	case "fail_on", "ready_on":
		var s string
		if s, err = str(); err == nil {
			if _, rerr := regexp.Compile(s); rerr != nil {
				return fmt.Errorf("%s: %v", key, rerr)
			}
			if field == "fail_on" {
				t.FailOn = s
			} else {
				t.ReadyOn = s
			}
		}
	case "ready_http", "ready_tcp":
		// Only the form is checked here; which hosts a probe may reach is the daemon's decision at submit.
		var s string
		if s, err = str(); err == nil && field == "ready_http" {
			t.ReadyHTTP, err = s, probe.Validate(s, "", []string{probe.AnyHost})
		} else if err == nil {
			t.ReadyTCP, err = s, probe.Validate("", s, []string{probe.AnyHost})
		}
		if err != nil {
			return fmt.Errorf("%s: %v", key, err)
		}
	case "ready_cmd":
		t.ReadyCmd, err = str()
	case "needs":
		var l []string
		if l, err = list(); err == nil {
			for _, n := range l {
				if _, perr := capability.ParseNeed(n); perr != nil {
					return fmt.Errorf("%s: %v", key, perr)
				}
			}
			t.Needs = l
		}
	case "locks":
		t.Locks, err = list()
	case "resources":
		var l []string
		if l, err = list(); err == nil {
			for _, rs := range l {
				if _, _, perr := ParseResource(rs); perr != nil {
					return fmt.Errorf("%s: %v", key, perr)
				}
			}
			t.Resources = l
		}
	case "outputs":
		t.Outputs, err = list()
	case "reuse_on":
		if t.ReuseOn, err = list(); err == nil {
			if gerr := fingerprint.CheckGlobs(t.ReuseOn); gerr != nil {
				return fmt.Errorf("%s: %v", key, gerr)
			}
		}
	default:
		return fmt.Errorf("%w %s (a task has cmd, dir, description, kind, weight, timeout, idle_timeout, "+
			"fail_on, ready_on, ready_http, ready_tcp, ready_cmd, needs, locks, resources, outputs, reuse_on and [tasks.%s.env])", errUnknown, key, name)
	}
	return err
}
