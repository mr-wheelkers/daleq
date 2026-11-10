// Package project applies a repository's .daleq.toml to a job before it is submitted: the environment its commands
// need and the submit options it usually wants. It runs in the client, so the daemon sees an ordinary request and
// reuse keeps working on the expanded values.
package project

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/model"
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
	Env    []string // names of the variables it set, sorted (never values)
	Pinned bool     // it pinned the job to this machine, because a value only makes sense here
}

type variable struct {
	value string
	local bool // names something on this machine: from the local file, or built on {{root}} or {{main}}
}

type config struct {
	env         map[string]variable
	kind        model.Kind
	weight      int
	timeout     int
	idleTimeout *int
}

// Apply fills r from the project config of r.Cwd. What the request sets itself always wins.
func Apply(r *model.Request) (Applied, error) {
	var out Applied
	dir, err := filepath.Abs(r.Cwd)
	if err != nil {
		return out, nil
	}
	root, main := locate(dir)
	if root == "" {
		return out, nil
	}
	cfg := config{env: map[string]variable{}}
	if err := cfg.read(filepath.Join(root, File), root, main, false); err != nil {
		return out, err
	}
	if err := cfg.read(filepath.Join(main, LocalFile), root, main, true); err != nil {
		return out, err
	}

	if r.Kind == "" {
		r.Kind = cfg.kind
	}
	if r.Weight == 0 {
		r.Weight = cfg.weight
	}
	if r.TimeoutSec == 0 {
		r.TimeoutSec = cfg.timeout
	}
	if r.IdleTimeoutSec == nil {
		r.IdleTimeoutSec = cfg.idleTimeout
	}

	local := false
	for k, v := range cfg.env {
		if _, set := r.Env[k]; set {
			continue
		}
		if r.Env == nil {
			r.Env = map[string]string{}
		}
		r.Env[k] = v.value
		out.Env = append(out.Env, k)
		local = local || v.local
	}
	sort.Strings(out.Env)
	// A path on this machine would be wrong on another one. An explicit --node or --os is the caller's decision.
	if local && !r.Here && r.Node == "" && r.OS == "" {
		r.Here = true
		out.Pinned = true
	}
	return out, nil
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

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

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
		if err := c.set(k, values[k], root, main, local); err != nil {
			return fmt.Errorf("%s: %v", path, err)
		}
	}
	return nil
}

func (c *config) set(key string, v tomlite.Value, root, main string, local bool) error {
	if name, ok := strings.CutPrefix(key, "env."); ok {
		if !envName.MatchString(name) {
			return fmt.Errorf("%q is not a variable name", name)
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
	default:
		return fmt.Errorf("unknown key %s (expected [env] variables or defaults.kind, weight, timeout, idle_timeout)", key)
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
