// Package tomlite reads the small subset of TOML daleq's config files use.
package tomlite

import (
	"fmt"
	"strconv"
	"strings"
)

// Value is a value of the subset of TOML daleq reads: strings, integers, booleans, string arrays.
type Value struct {
	str   *string
	num   *int
	b     *bool
	array []string
	isArr bool
}

// String returns the value when it is a string.
func (v Value) String() (string, bool) {
	if v.str != nil {
		return *v.str, true
	}
	return "", false
}

// Bool returns the value when it is a boolean.
func (v Value) Bool() (bool, bool) {
	if v.b != nil {
		return *v.b, true
	}
	return false, false
}

// Int returns the value when it is an integer.
func (v Value) Int() (int, bool) {
	if v.num != nil {
		return *v.num, true
	}
	return 0, false
}

// Strings returns an array, or a single string as a one-item array.
func (v Value) Strings() ([]string, bool) {
	if v.isArr {
		return v.array, true
	}
	if v.str != nil {
		return []string{*v.str}, true
	}
	return nil, false
}

// Parse reads key = value lines. A [section] prefixes the keys under it: "section.key".
func Parse(text string) (map[string]Value, error) {
	out := map[string]Value{}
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
		val, err := parseValue(strings.TrimSpace(v))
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

func parseValue(t string) (Value, error) {
	switch t {
	case "true", "false":
		b := t == "true"
		return Value{b: &b}, nil
	}
	if n, err := strconv.Atoi(t); err == nil {
		return Value{num: &n}, nil
	}
	if s, ok := unquote(t); ok {
		return Value{str: &s}, nil
	}
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
		inner := strings.TrimSpace(t[1 : len(t)-1])
		v := Value{isArr: true, array: []string{}}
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
	return Value{}, fmt.Errorf("cannot read value %s", t)
}
