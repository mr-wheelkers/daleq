// Package claudeperm reads the Bash deny rules from Claude Code's settings files, so daleq refuses a job that
// Claude Code would refuse to run as a Bash command. A command an agent hands to daleq never passes through
// Claude Code's Bash permission check (it is an MCP tool argument, or the tail of an allowed `daleq submit`), so
// without this, allowing daleq once would quietly step around every Bash deny rule the user wrote.
//
// Only deny rules are honoured: daleq cannot ask the user anything, and allow rules grant nothing here (the user
// already approved the daleq tool call itself).
package claudeperm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Rule is one Bash deny rule and where it came from.
type Rule struct {
	Spec   string // the text inside Bash(…); "" for a bare "Bash", which denies every command
	Source string // the settings file
	re     *regexp.Regexp
}

// Text is the rule as written in settings.
func (r Rule) Text() string {
	if r.Spec == "" {
		return "Bash"
	}
	return "Bash(" + r.Spec + ")"
}

// ManagedSettings are the files an administrator uses to set policy for Claude Code on this OS.
var ManagedSettings = func() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"/Library/Application Support/ClaudeCode/managed-settings.json"}
	case "windows":
		return []string{`C:\Program Files\ClaudeCode\managed-settings.json`, `C:\ProgramData\ClaudeCode\managed-settings.json`}
	default:
		return []string{"/etc/claude-code/managed-settings.json"}
	}
}()

// SettingsFiles lists the Claude Code settings files that apply to commands run in dirs: managed policy, the
// user's (~/.claude, or $CLAUDE_CONFIG_DIR), and .claude/settings.json and settings.local.json in each dir and
// every directory above it. Taking every project file up the tree errs towards refusing: a rule the user wrote
// for a parent project still holds in its subdirectories.
func SettingsFiles(dirs ...string) []string {
	var files []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		key := p
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			key = strings.ToLower(p)
		}
		if !seen[key] {
			seen[key] = true
			files = append(files, p)
		}
	}
	for _, m := range ManagedSettings {
		add(m)
	}
	userDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if userDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			userDir = filepath.Join(home, ".claude")
		}
	}
	if userDir != "" {
		add(filepath.Join(userDir, "settings.json"))
		add(filepath.Join(userDir, "settings.local.json"))
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		for d := filepath.Clean(dir); ; {
			add(filepath.Join(d, ".claude", "settings.json"))
			add(filepath.Join(d, ".claude", "settings.local.json"))
			parent := filepath.Dir(d)
			if parent == d {
				break
			}
			d = parent
		}
	}
	return files
}

// Load reads the Bash deny rules of the settings files that apply in dirs. Missing files are skipped; a file that
// exists but cannot be read or parsed is an error, so a broken settings file never silently drops its rules.
func Load(dirs ...string) ([]Rule, error) {
	var rules []Rule
	for _, f := range SettingsFiles(dirs...) {
		data, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("claude settings %s: %w", f, err)
		}
		var s struct {
			Permissions struct {
				Deny []string `json:"deny"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, fmt.Errorf("claude settings %s: %w", f, err)
		}
		for _, d := range s.Permissions.Deny {
			if r, ok := parseRule(d, f); ok {
				rules = append(rules, r)
			}
		}
	}
	return rules, nil
}

// parseRule turns "Bash", "Bash(cmd)", "Bash(prefix:*)" or "Bash(glob with *)" into a rule; other tools' rules
// are not daleq's business.
func parseRule(s, source string) (Rule, bool) {
	s = strings.TrimSpace(s)
	if s == "Bash" || s == "Bash()" || s == "Bash(*)" {
		return Rule{Source: source}, true
	}
	if !strings.HasPrefix(s, "Bash(") || !strings.HasSuffix(s, ")") {
		return Rule{}, false
	}
	spec := strings.TrimSpace(s[len("Bash(") : len(s)-1])
	var pat string
	switch {
	case strings.HasSuffix(spec, ":*"): // legacy prefix rule: the words before :* start the command
		pat = regexp.QuoteMeta(strings.TrimSpace(strings.TrimSuffix(spec, ":*"))) + `(\s.*)?`
	case strings.Contains(spec, "*"): // * matches anything; a trailing " *" also matches the bare command
		trailing := strings.HasSuffix(spec, " *")
		base := spec
		if trailing {
			base = strings.TrimSuffix(spec, " *")
		}
		parts := strings.Split(base, "*")
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		pat = strings.Join(parts, ".*")
		if trailing {
			pat += `(\s.*)?`
		}
	default:
		pat = regexp.QuoteMeta(spec)
	}
	re, err := regexp.Compile(`(?s)^` + pat + `$`)
	if err != nil {
		return Rule{}, false
	}
	return Rule{Spec: spec, Source: source, re: re}, true
}

// Denied returns the first rule that denies cmd, if any. The command is checked as a whole and part by part
// (split at ; & && || | and newlines, leading VAR=value assignments dropped), as Claude Code checks compound
// commands, so `cd x && rm -rf y` is caught by Bash(rm:*).
func Denied(rules []Rule, cmd string) (Rule, bool) {
	if strings.TrimSpace(cmd) == "" || len(rules) == 0 {
		return Rule{}, false
	}
	candidates := append([]string{strings.TrimSpace(cmd)}, parts(cmd)...)
	for _, r := range rules {
		if r.re == nil {
			return r, true // bare Bash: every command
		}
		for _, c := range candidates {
			if r.re.MatchString(c) {
				return r, true
			}
		}
	}
	return Rule{}, false
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=\S*\s+`)

// parts splits a command at unquoted ; & | and newlines (&& and || included), drops leading VAR=value
// assignments and surrounding ( ) { } of subshells and groups.
func parts(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		s = strings.TrimSpace(strings.TrimLeft(s, "({ "))
		s = strings.TrimSpace(strings.TrimRight(s, ")} "))
		for {
			loc := assignment.FindStringIndex(s)
			if loc == nil {
				break
			}
			s = s[loc[1]:]
		}
		if s != "" {
			out = append(out, s)
		}
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
			cur.WriteRune(r)
		case r == '\\' && i+1 < len(rs):
			cur.WriteRune(r)
			i++
			cur.WriteRune(rs[i])
		case r == ';' || r == '&' || r == '|' || r == '\n':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}
