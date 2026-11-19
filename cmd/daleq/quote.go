package main

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Several arguments after -- are a program and its arguments, which reach the program as typed. They are joined
// into one command line, quoted for the shell that will run the job: the request's --shell, else the default of
// the OS it runs on (--os), else, when the job could land on a node of either kind, nothing is quoted if no
// argument needs it in any shell, and otherwise the job is pinned to the client's own default shell (cmd.exe on
// Windows, sh elsewhere) so the quoting and the shell agree.

// commandFor turns the arguments after -- into the shell command a job runs, and the shell to pin the job to
// ("" = leave the request's as it is). One argument is a shell command as written (`-- 'make test | tail'`).
func commandFor(args []string, shell, goos, node string) (cmd, pin string, err error) {
	if len(args) == 1 {
		return args[0], "", nil
	}
	target := shell
	if target == "" && goos != "" {
		target = "sh" // the default on any OS but Windows, where cmd takes it
		if goos == "windows" {
			target = "cmd"
		}
	}
	if target == "" {
		if allPlain(args) {
			return strings.Join(args, " "), "", nil
		}
		if node != "" {
			return "", "", fmt.Errorf("the arguments after -- need quoting, and the shell that will run them on node %s is not known: "+
				"add --shell (cmd, sh, bash, powershell, pwsh) or --os, or pass the command as one argument written for that shell", node)
		}
		target = "sh"
		if runtime.GOOS == "windows" {
			target = "cmd"
		}
		pin = target
	}
	cmd, err = quoteFor(target, args)
	return cmd, pin, err
}

// quoteFor joins args into a command line for the named shell, each argument quoted where that shell would
// split or expand it.
func quoteFor(shell string, args []string) (string, error) {
	out := make([]string, len(args))
	for i, a := range args {
		var q string
		switch shell {
		case "sh", "bash":
			q = quoteSh(a)
		case "powershell", "pwsh":
			q = quotePowerShell(a)
		case "cmd":
			var err error
			if q, err = quoteCmd(a); err != nil {
				return "", fmt.Errorf("argument %d after --: %w", i+1, err)
			}
		default:
			return "", fmt.Errorf("unknown shell %q", shell)
		}
		out[i] = q
	}
	cmd := strings.Join(out, " ")
	if (shell == "powershell" || shell == "pwsh") && out[0] != args[0] {
		cmd = "& " + cmd // a quoted first word is a string to PowerShell, not a command to run
	}
	return cmd, nil
}

func isAlnum(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// plainIn reports whether a needs no quoting: it is not empty, every character is a letter, digit or one of
// extra, and it does not start with @ (echo-off in cmd, splatting in PowerShell).
func plainIn(a, extra string) bool {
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

// allPlain: no argument needs quoting in any shell daleq runs, so the joined line means the same in all of them.
func allPlain(args []string) bool {
	for _, a := range args {
		if !plainIn(a, "_@+=:./-") {
			return false
		}
	}
	return true
}

// quoteSh: single quotes, inside which sh and bash expand nothing; a ' ends them, so it becomes '\”.
func quoteSh(a string) string {
	if plainIn(a, "_@%+=:,./-") {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

// quotePowerShell: single quotes, inside which PowerShell expands nothing. PowerShell also takes the typographic
// single quotes (U+2018-U+201B) as quote marks, so each of them is doubled like '.
func quotePowerShell(a string) string {
	if plainIn(a, `_@+=:./-\`) {
		return a
	}
	var b strings.Builder
	b.WriteByte('\'')
	for _, c := range a {
		if c == '\'' || c >= '‘' && c <= '‛' {
			b.WriteRune(c)
		}
		b.WriteRune(c)
	}
	b.WriteByte('\'')
	return b.String()
}

// quoteCmd: double quotes, inside which cmd.exe takes & | < > ^ ( ) literally. What cmd.exe cannot be given
// safely is refused: a " (cmd has no escape for it inside quotes, so it would end them), % (%VAR% expands even
// inside quotes, and ^ does not stop it there), ! (expands under delayed expansion, which the registry can turn
// on) and control characters (a line break ends the command). Trailing backslashes are doubled so that a
// program parsing its command line the usual way (the C runtime's rules) does not read \" as a literal quote.
func quoteCmd(a string) (string, error) {
	for _, c := range a {
		switch {
		case c == '"' || c == '%' || c == '!':
			return "", fmt.Errorf("%q contains %c, which cmd.exe cannot be passed safely in an argument; "+
				"pass the whole command as one argument written for cmd.exe, or use --shell bash or --shell pwsh", a, c)
		case c < 0x20 || c == 0x7f:
			return "", fmt.Errorf("%q contains a control character, which cmd.exe cannot be passed in an argument; "+
				"use --shell bash or --shell pwsh", a)
		}
	}
	if plainIn(a, `_@+=:./-\`) {
		return a, nil
	}
	n := len(a) - len(strings.TrimRight(a, `\`))
	return `"` + a + strings.Repeat(`\`, n) + `"`, nil
}

// shellFamily is the shell family a one-string command was written for, when nothing else says where it runs: see
// model.Request.ShellFamily. Several arguments are quoted for a shell already (commandFor), and pinned by it.
func shellFamily(r model.Request) string {
	if r.Shell != "" || r.OS != "" || r.Node != "" || r.Plugin != "" {
		return ""
	}
	if fam := proc.SyntaxFamily(r.Cmd); fam != "" {
		return fam
	}
	return proc.SyntaxFamily(r.ReadyCmd) // the ready probe's command runs under the same shell
}
