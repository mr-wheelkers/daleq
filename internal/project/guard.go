package project

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/tomlite"
)

// Guard is the [guard] table of a checkout: what the Claude Code hook keeps an agent from changing there.
//
// Every source can only add to it. `tests = false`, or a pattern that is no longer listed, takes nothing away from
// what the other file (or the user's environment) turned on: a committed .daleq.toml may switch the guard on for
// everyone, but nothing a repository carries can switch off a user's own setting.
type Guard struct {
	Root    string   // the checkout holding the directory asked about, "" when there is none
	Main    string   // its main checkout, where .daleq.local.toml is read from
	Tests   bool     // tests = true in either file
	Protect []string // extra patterns of files to treat like tests, from both files
	Source  string   // the file that turned it on
	Broken  string   // a [guard] table that could not be read ("path: why"); Tests is true then
}

// LoadGuard reads the [guard] table for the checkout holding dir. It never fails: a [guard] table that cannot be
// read counts as on (see Broken), so breaking the file is not a way to switch the guard off.
func LoadGuard(dir string) Guard {
	var g Guard
	dir, err := filepath.Abs(dir)
	if err != nil {
		return g
	}
	g.Root, g.Main = locate(dir)
	if g.Root == "" {
		return g
	}
	for _, path := range []string{filepath.Join(g.Root, File), filepath.Join(g.Main, LocalFile)} {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var tests bool
		var protect []string
		if err == nil {
			tests, protect, err = ParseGuard(string(data))
		}
		if err != nil {
			tests = true
			if g.Broken == "" {
				g.Broken = fmt.Sprintf("%s: %v", path, err)
			}
		}
		if tests && g.Source == "" {
			g.Source = path
		}
		g.Tests = g.Tests || tests
		g.Protect = append(g.Protect, protect...)
	}
	return g
}

// ParseGuard reads the [guard] table out of the text of a .daleq.toml. Only the lines of that table are parsed, so
// a mistake elsewhere in the file neither hides the table nor turns it on.
func ParseGuard(text string) (tests bool, protect []string, err error) {
	var lines []string
	section := ""
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			head := line
			if i := strings.Index(head, "#"); i >= 0 {
				head = strings.TrimSpace(head[:i])
			}
			if strings.HasSuffix(head, "]") {
				section = strings.TrimSpace(head[1 : len(head)-1])
				continue
			}
		}
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case section == "guard":
			lines = append(lines, "guard."+line)
		case section == "" && strings.HasPrefix(line, "guard."):
			lines = append(lines, line)
		}
	}
	values, err := tomlite.Parse(strings.Join(lines, "\n"))
	if err != nil {
		msg := err.Error()
		if _, rest, ok := strings.Cut(msg, ": "); ok && strings.HasPrefix(msg, "line ") {
			msg = rest // the line number counts the table's lines, not the file's
		}
		return false, nil, fmt.Errorf("[guard]: %s", msg)
	}
	for key, v := range values {
		if err := checkGuardKey(key, v); errors.Is(err, errUnknown) {
			continue // a newer daleq's key, or a typo: submit names it
		} else if err != nil {
			return false, nil, err
		}
		switch key {
		case "guard.tests":
			tests, _ = v.Bool()
		case "guard.protect":
			protect, _ = v.Strings()
		}
	}
	return tests, protect, nil
}

// checkGuardKey checks one key of [guard]. The hook applies the table; submit only reports keys it does not know.
func checkGuardKey(key string, v tomlite.Value) error {
	switch key {
	case "guard.tests":
		if _, ok := v.Bool(); !ok {
			return fmt.Errorf("%s must be true or false", key)
		}
	case "guard.protect":
		l, ok := v.Strings()
		if !ok {
			return fmt.Errorf("%s must be a string or an array of strings", key)
		}
		for _, p := range l {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("%s has an empty pattern", key)
			}
		}
	default:
		return fmt.Errorf("%w %s ([guard] has tests and protect)", errUnknown, key)
	}
	return nil
}
