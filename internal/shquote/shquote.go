// Package shquote quotes one argument for sh and bash. `daleq submit` uses it for the arguments after --, and the
// PreToolUse hook for the command line it rewrites, so both agree on what needs quoting.
package shquote

import "strings"

// ShPlain are the characters besides letters and digits that sh and bash take literally anywhere in a word.
const ShPlain = "_@%+=:,./-"

func isAlnum(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Plain reports whether a needs no quoting: it is not empty, every character is a letter, digit or one of
// extra, and it does not start with @ (echo-off in cmd, splatting in PowerShell).
func Plain(a, extra string) bool {
	if a == "" || a[0] == '@' {
		return false
	}
	for _, c := range a {
		if !isAlnum(c) && !strings.ContainsRune(extra, c) {
			return false
		}
	}
	return true
}

// Sh: single quotes, inside which sh and bash expand nothing; a ' ends them, so it becomes '\”.
func Sh(a string) string {
	if Plain(a, ShPlain) {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}
