package proc

import (
	"fmt"
	"os/exec"
	"runtime"
)

// Shells a job may ask for. "" is the platform's: sh with pipefail, or cmd.exe on Windows.
var Shells = []string{"sh", "bash", "cmd", "powershell", "pwsh"}

// ShellNamed runs cmd under a named shell ("" = the default, with pipefail where the shell has it).
func ShellNamed(name, cmd string) (*exec.Cmd, error) {
	switch name {
	case "":
		return ShellPipefail(cmd), nil
	case "cmd":
		if runtime.GOOS != "windows" {
			return nil, fmt.Errorf("shell cmd is Windows only")
		}
		return Shell(cmd), nil
	case "powershell", "pwsh":
		return exec.Command(name, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", cmd), nil
	case "sh", "bash":
		bin := Resolve(name)
		if bin == "" {
			if runtime.GOOS == "windows" {
				return nil, fmt.Errorf("shell %s: no Git Bash found (install Git for Windows, or set DALEQ_BASH to a bash.exe; the WSL launcher is not used)", name)
			}
			return nil, fmt.Errorf("shell %s: not found on PATH", name)
		}
		return exec.Command(bin, "-c", cmd), nil
	}
	return nil, fmt.Errorf("unknown shell %q (one of %v)", name, Shells)
}

// ShellNeeds is what a node must have for a shell: its OS and its capability.
func ShellNeeds(name string) (goos, capability string) {
	switch name {
	case "cmd":
		return "windows", ""
	case "powershell":
		return "", "powershell"
	case "pwsh":
		return "", "pwsh"
	case "bash":
		return "", "bash"
	}
	return "", ""
}

// SyntaxFamily is the shell family ("sh" or "cmd") a one-string command was written for, when it uses shell syntax and names no shell:
// the submitter's default (sh, or cmd.exe on Windows). Without it, `python3 --version; uname -s` from a Mac could
// land on a Windows node and reach cmd.exe, which does not split on ";". A command of plain words runs the same
// under every shell and pins nothing.
func SyntaxFamily(cmd string) string {
	for _, c := range cmd {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ' ':
		case c == '_', c == '@', c == '+', c == '=', c == ':', c == ',', c == '.', c == '/', c == '-':
		default:
			if runtime.GOOS == "windows" {
				return "cmd"
			}
			return "sh"
		}
	}
	return ""
}
