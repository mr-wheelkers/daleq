package ios

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ConfigFile is the per-project settings file, kept compatible with simq.
const ConfigFile = ".simq.toml"

// tomlValue is a value of the subset of TOML .simq.toml uses: strings, integers, booleans, string arrays.
type tomlValue struct {
	str   *string
	num   *int
	b     *bool
	array []string
	isArr bool
}

func (v tomlValue) String() (string, bool) {
	if v.str != nil {
		return *v.str, true
	}
	return "", false
}

func (v tomlValue) Strings() ([]string, bool) {
	if v.isArr {
		return v.array, true
	}
	if v.str != nil {
		return []string{*v.str}, true
	}
	return nil, false
}

// parseTOML reads key = value lines (with [section] prefixes) — enough for .simq.toml.
func parseTOML(text string) (map[string]tomlValue, error) {
	out := map[string]tomlValue{}
	section := ""
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripComment(raw))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("line %d: expected key = value", i+1)
		}
		val, err := parseTOMLValue(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", i+1, err)
		}
		if section != "" {
			k = section + "." + k
		}
		out[k] = val
	}
	return out, nil
}

func stripComment(line string) string {
	var q rune
	for i, c := range line {
		switch {
		case q != 0:
			if c == q {
				q = 0
			}
		case c == '"' || c == '\'':
			q = c
		case c == '#':
			return line[:i]
		}
	}
	return line
}

func unquote(t string) (string, bool) {
	if len(t) < 2 || (t[0] != '"' && t[0] != '\'') || t[len(t)-1] != t[0] {
		return "", false
	}
	inner := t[1 : len(t)-1]
	if t[0] == '"' {
		inner = strings.ReplaceAll(strings.ReplaceAll(inner, `\"`, `"`), `\\`, `\`)
	}
	return inner, true
}

func parseTOMLValue(t string) (tomlValue, error) {
	switch t {
	case "true", "false":
		b := t == "true"
		return tomlValue{b: &b}, nil
	}
	if n, err := strconv.Atoi(t); err == nil {
		return tomlValue{num: &n}, nil
	}
	if s, ok := unquote(t); ok {
		return tomlValue{str: &s}, nil
	}
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
		inner := strings.TrimSpace(t[1 : len(t)-1])
		v := tomlValue{isArr: true, array: []string{}}
		if inner == "" {
			return v, nil
		}
		var items []string
		var cur strings.Builder
		var q rune
		for _, c := range inner {
			switch {
			case q != 0:
				cur.WriteRune(c)
				if c == q {
					q = 0
				}
			case c == '"' || c == '\'':
				q = c
				cur.WriteRune(c)
			case c == ',':
				items = append(items, cur.String())
				cur.Reset()
			default:
				cur.WriteRune(c)
			}
		}
		if strings.TrimSpace(cur.String()) != "" {
			items = append(items, cur.String())
		}
		for _, it := range items {
			s, ok := unquote(strings.TrimSpace(it))
			if !ok {
				return v, fmt.Errorf("array items must be strings: %s", strings.TrimSpace(it))
			}
			v.array = append(v.array, s)
		}
		return v, nil
	}
	return tomlValue{}, fmt.Errorf("cannot read value %s", t)
}

// ProjectConfig is .simq.toml plus what autodetection fills in.
type ProjectConfig struct {
	File             string   `json:"file,omitempty"`
	Workdir          string   `json:"workdir"`
	Project          string   `json:"project,omitempty"`
	Workspace        string   `json:"workspace,omitempty"`
	Scheme           string   `json:"scheme"`
	TestPlan         string   `json:"test_plan,omitempty"`
	Configuration    string   `json:"configuration,omitempty"`
	Generate         string   `json:"generate,omitempty"`
	BuildArgs        []string `json:"build_args,omitempty"`
	Skip             []string `json:"skip,omitempty"`
	FingerprintPaths []string `json:"fingerprint,omitempty"`
	Device           string   `json:"device,omitempty"`
	Runtime          string   `json:"runtime,omitempty"`
	Timeout          int      `json:"timeout,omitempty"`
	BuildTimeout     int      `json:"build_timeout,omitempty"`
	TestTimeout      int      `json:"test_timeout,omitempty"`
	IdleTimeout      *int     `json:"idle_timeout,omitempty"`
}

var knownKeys = map[string]bool{"workdir": true, "project": true, "workspace": true, "scheme": true, "test_plan": true,
	"configuration": true, "generate": true, "build_args": true, "skip": true, "fingerprint": true, "device": true,
	"runtime": true, "timeout": true, "build_timeout": true, "test_timeout": true, "idle_timeout": true,
	"snapshot": true, "shards": true}

// LoadProject looks for .simq.toml from dir up to the git root (or the home directory), then fills in what is
// missing from the single workspace or project in the working directory.
func LoadProject(dir string) (ProjectConfig, error) {
	start, _ := filepath.Abs(dir)
	home, _ := os.UserHomeDir()
	stop := gitTop(start)
	var found string
	cur := start
	for i := 0; i < 12; i++ {
		cand := filepath.Join(cur, ConfigFile)
		if _, err := os.Stat(cand); err == nil {
			found = cand
			break
		}
		if cur == stop || cur == home || cur == "/" || filepath.Dir(cur) == cur {
			break
		}
		cur = filepath.Dir(cur)
	}
	base := start
	if found != "" {
		base = filepath.Dir(found)
	}
	cfg := ProjectConfig{File: found, Workdir: base}
	if found != "" {
		data, err := os.ReadFile(found)
		if err != nil {
			return cfg, err
		}
		v, err := parseTOML(string(data))
		if err != nil {
			return cfg, fmt.Errorf("%s: %v", found, err)
		}
		for k := range v {
			if !knownKeys[k] {
				return cfg, fmt.Errorf("unknown key %s in %s", k, found)
			}
		}
		str := func(k string, dst *string) {
			if s, ok := v[k].String(); ok {
				*dst = s
			}
		}
		num := func(k string, dst *int) {
			if x := v[k]; x.num != nil {
				*dst = *x.num
			}
		}
		if w, ok := v["workdir"].String(); ok {
			cfg.Workdir = abs(base, w)
		}
		str("project", &cfg.Project)
		str("workspace", &cfg.Workspace)
		str("scheme", &cfg.Scheme)
		str("test_plan", &cfg.TestPlan)
		str("configuration", &cfg.Configuration)
		str("generate", &cfg.Generate)
		str("device", &cfg.Device)
		str("runtime", &cfg.Runtime)
		if a, ok := v["build_args"].Strings(); ok {
			cfg.BuildArgs = a
		}
		if a, ok := v["skip"].Strings(); ok {
			cfg.Skip = a
		}
		if a, ok := v["fingerprint"].Strings(); ok {
			for _, p := range a {
				cfg.FingerprintPaths = append(cfg.FingerprintPaths, abs(base, p))
			}
		}
		num("timeout", &cfg.Timeout)
		num("build_timeout", &cfg.BuildTimeout)
		num("test_timeout", &cfg.TestTimeout)
		if x := v["idle_timeout"]; x.num != nil {
			n := *x.num
			cfg.IdleTimeout = &n
		}
	}
	cfg.autodetect()
	if cfg.Scheme == "" {
		return cfg, fmt.Errorf("no scheme: pass scheme or set it in %s (no single project/workspace in %s)", ConfigFile, cfg.Workdir)
	}
	return cfg, nil
}

func abs(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

func (c *ProjectConfig) autodetect() {
	// A generated project may not exist yet; picking one up would make the same config mean two builds.
	if c.Generate != "" && c.Project == "" && c.Workspace == "" {
		return
	}
	stem := func(p string) string { return strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)) }
	if c.Project != "" || c.Workspace != "" {
		if c.Scheme == "" {
			if c.Workspace != "" {
				c.Scheme = stem(c.Workspace)
			} else {
				c.Scheme = stem(c.Project)
			}
		}
		return
	}
	entries, _ := os.ReadDir(c.Workdir)
	var ws, ps []string
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e.Name(), ".xcworkspace"):
			ws = append(ws, e.Name())
		case strings.HasSuffix(e.Name(), ".xcodeproj"):
			ps = append(ps, e.Name())
		}
	}
	if len(ws) == 1 {
		c.Workspace = ws[0]
	} else if len(ps) == 1 {
		c.Project = ps[0]
	}
	if c.Scheme == "" {
		if c.Workspace != "" {
			c.Scheme = stem(c.Workspace)
		} else if c.Project != "" {
			c.Scheme = stem(c.Project)
		}
	}
}

func gitTop(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

var skippedNames = map[string]bool{".git": true, "build": true, "DerivedData": true, ".build": true, "xcuserdata": true,
	".swiftpm": true, "Pods": true, "node_modules": true, ".DS_Store": true}

// SourceFingerprint hashes what a build depends on: in git, the tree of the scopes at HEAD plus working-tree
// changes and untracked files under them; elsewhere path, size and mtime of every file, skipping build output.
func SourceFingerprint(dir string, scopes []string) string {
	if len(scopes) == 0 {
		scopes = []string{dir}
	}
	if root := gitTop(dir); root != "" {
		git := func(args ...string) string {
			out, _ := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
			return strings.TrimSpace(string(out))
		}
		var rel []string
		for _, s := range scopes {
			r, err := filepath.Rel(realpath(root), realpath(s))
			if err != nil || strings.HasPrefix(r, "..") {
				r = s
			}
			rel = append(rel, r)
		}
		var parts []string
		for _, r := range rel {
			spec := "HEAD:" + r
			if r == "." {
				spec = "HEAD^{tree}"
			}
			parts = append(parts, "tree "+r+" "+git("rev-parse", spec))
		}
		parts = append(parts, "diff "+sha(git(append([]string{"diff", "--binary", "HEAD", "--"}, rel...)...)))
		if u := git(append([]string{"ls-files", "--others", "--exclude-standard", "--"}, rel...)...); u != "" {
			files := strings.Split(u, "\n")
			sort.Strings(files)
			hashes := strings.Split(git(append([]string{"hash-object", "--"}, files...)...), "\n")
			var lines []string
			for i, f := range files {
				h := ""
				if i < len(hashes) {
					h = hashes[i]
				}
				lines = append(lines, f+" "+h)
			}
			parts = append(parts, "untracked "+sha(strings.Join(lines, "\n")))
		}
		return sha(strings.Join(parts, "\n"))
	}
	var lines []string
	for _, s := range scopes {
		_ = filepath.WalkDir(s, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			name := d.Name()
			if p != s && (skippedNames[name] || strings.HasSuffix(name, ".xcresult")) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if fi, err := d.Info(); err == nil {
				lines = append(lines, fmt.Sprintf("%s %d %d", p, fi.Size(), fi.ModTime().UnixNano()))
			}
			return nil
		})
	}
	sort.Strings(lines)
	return sha(strings.Join(lines, "\n"))
}

func realpath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}
