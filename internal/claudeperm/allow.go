package claudeperm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// The PreToolUse hook rewrites some commands into a `daleq submit` and lets Claude Code run that without asking
// (internal/hook). For that it needs two more lists than Load reads: ask rules, which a command keeps when it is
// rewritten, and allow rules, which say whether Claude Code would have run the `daleq submit` unasked anyway.

// readRules reads the Bash rules of one list (deny, ask, allow) of the files that exist. A file that cannot be read
// or parsed is an error.
func readRules(files []string, list string) ([]Rule, error) {
	var rules []Rule
	for _, f := range files {
		data, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("claude settings %s: %w", f, err)
		}
		var s struct {
			Permissions map[string]json.RawMessage `json:"permissions"`
		}
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, fmt.Errorf("claude settings %s: %w", f, err)
		}
		var specs []string
		if raw, ok := s.Permissions[list]; ok {
			if err := json.Unmarshal(raw, &specs); err != nil {
				return nil, fmt.Errorf("claude settings %s: permissions.%s: %w", f, list, err)
			}
		}
		for _, spec := range specs {
			if r, ok := parseRule(spec, f); ok {
				rules = append(rules, r)
			}
		}
	}
	return rules, nil
}

// LoadAsk reads the Bash ask rules of the files Load reads.
func LoadAsk(dirs ...string) ([]Rule, error) { return readRules(SettingsFiles(dirs...), "ask") }

// managedOnly reports whether a managed settings file says that only managed permission rules count.
func managedOnly() (bool, error) {
	for _, f := range ManagedSettings {
		data, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("claude settings %s: %w", f, err)
		}
		var s struct {
			Only        bool `json:"allowManagedPermissionRulesOnly"`
			Permissions struct {
				Only bool `json:"allowManagedPermissionRulesOnly"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal(data, &s); err != nil {
			return false, fmt.Errorf("claude settings %s: %w", f, err)
		}
		if s.Only || s.Permissions.Only {
			return true, nil
		}
	}
	return false, nil
}

// LoadAllow reads the Bash allow rules in force for a session whose project root is projectDir ("" = not known):
// managed policy, the user's settings.json, and the project's own .claude/settings.json and settings.local.json.
// Load takes every file that might hold a rule, because a deny rule found there only refuses; a rule found here
// grants, so this takes only the files Claude Code is known to read: nothing from a parent directory, nothing from
// the directory a command happens to run in. With allowManagedPermissionRulesOnly, only managed rules count.
func LoadAllow(projectDir string) ([]Rule, error) {
	files := append([]string(nil), ManagedSettings...)
	only, err := managedOnly()
	if err != nil {
		return nil, err
	}
	if !only {
		userDir := os.Getenv("CLAUDE_CONFIG_DIR")
		if userDir == "" {
			if home, err := os.UserHomeDir(); err == nil {
				userDir = filepath.Join(home, ".claude")
			}
		}
		if userDir != "" {
			files = append(files, filepath.Join(userDir, "settings.json"))
		}
		if projectDir != "" {
			files = append(files, filepath.Join(projectDir, ".claude", "settings.json"),
				filepath.Join(projectDir, ".claude", "settings.local.json"))
		}
	}
	return readRules(files, "allow")
}

// Covers reports whether the rule matches cmd as it stands. It is for a single simple command: nothing is split
// off and no wrapper is looked through, which would find matches Claude Code does not.
func (r Rule) Covers(cmd string) bool {
	return r.re == nil || r.re.MatchString(cmd)
}
