// Package buildout gives the jobs a machine runs for other machines of a cluster a build folder of their own,
// inside daleq's folder, and removes those folders once they are old. Such a job may build only there: daleq
// cleans up inside its folder and nowhere else, so build output elsewhere would stay for good.
package buildout

import (
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// rootVars name a directory Cargo builds into.
var rootVars = []string{"CARGO_TARGET_DIR", "CARGO_BUILD_TARGET_DIR", "CARGO_BUILD_BUILD_DIR"}

// setsRoot matches what comes right before such a directory in a command: VAR=, $env:VAR = or --target-dir.
var setsRoot = regexp.MustCompile(`(?:^|[^A-Za-z0-9_$])(?:(?:CARGO_TARGET_DIR|CARGO_BUILD_TARGET_DIR|CARGO_BUILD_BUILD_DIR)=|` +
	`--target-dir(?:=|[ \t]+))|\$(?i:env):(?:CARGO_TARGET_DIR|CARGO_BUILD_TARGET_DIR|CARGO_BUILD_BUILD_DIR)[ \t]*=[ \t]*`)

// Roots lists the build directories a job names in its command or its environment, absolute. It reads the command
// as text: a path the command computes ($(…), a variable of its own) is left out.
func Roots(cmd, cwd string, env map[string]string) []string {
	get := func(name string) (string, bool) {
		if v, ok := env[name]; ok {
			return v, true
		}
		if runtime.GOOS == "windows" {
			for k, v := range env {
				if strings.EqualFold(k, name) {
					return v, true
				}
			}
			if name == "HOME" {
				v, ok := env["USERPROFILE"]
				return v, ok
			}
		}
		return "", false
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		if !filepath.IsAbs(p) || seen[p] || filepath.Dir(p) == p {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, name := range rootVars {
		if v, ok := get(name); ok && !strings.Contains(v, "{") { // build-dir may hold {templates}
			add(v)
		}
	}
	for _, m := range setsRoot.FindAllStringIndex(cmd, -1) {
		if v, ok := word(cmd[m[1]:], get); ok {
			add(v)
		}
	}
	return out
}

// word reads the shell word at the start of s, quotes and known variables resolved. ok is false when the word
// holds anything that only a shell could resolve.
func word(s string, get func(string) (string, bool)) (string, bool) {
	var b strings.Builder
	quote := byte(0)
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				b.WriteByte(c)
			}
			i++
		case c == '"':
			if quote == '"' {
				quote = 0
			} else {
				quote = '"'
			}
			i++
		case c == '\'' && quote == 0:
			quote = '\''
			i++
		case c == '`':
			return "", false
		case c == '$':
			name, n := varName(s[i:])
			v, ok := get(name)
			if n == 0 || !ok {
				return "", false
			}
			b.WriteString(v)
			i += n
		case c == '%' && runtime.GOOS == "windows":
			end := strings.IndexByte(s[i+1:], '%')
			if end < 0 {
				return "", false
			}
			v, ok := get(s[i+1 : i+1+end])
			if !ok {
				return "", false
			}
			b.WriteString(v)
			i += end + 2
		case quote == 0 && strings.IndexByte(" \t\r\n;&|()<>", c) >= 0:
			return b.String(), true
		case quote == 0 && strings.IndexByte("*?[{", c) >= 0:
			return "", false
		case c == '\\' && i+1 < len(s) && (s[i+1] == ' ' || runtime.GOOS != "windows"):
			b.WriteByte(s[i+1])
			i += 2
		case c == '~' && i == 0 && (len(s) == 1 || strings.IndexByte("/\\ \t;&|\n", s[1]) >= 0):
			home, ok := get("HOME")
			if !ok {
				return "", false
			}
			b.WriteString(home)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), quote == 0
}

var varRE = regexp.MustCompile(`^\$(?:(?i:env):([A-Za-z_][A-Za-z0-9_]*)|\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))`)

// varName reads the variable at the start of s: its name, and how long it is written (0 = not a plain one).
func varName(s string) (string, int) {
	m := varRE.FindStringSubmatch(s)
	if m == nil {
		return "", 0
	}
	return m[1] + m[2] + m[3], len(m[0])
}

// EnvMap turns an environment list into a map; the last value of a name counts, as it does for a process.
func EnvMap(list []string) map[string]string {
	m := make(map[string]string, len(list))
	for _, kv := range list {
		if i := strings.IndexByte(kv, '='); i > 0 {
			m[kv[:i]] = kv[i+1:]
		}
	}
	return m
}
