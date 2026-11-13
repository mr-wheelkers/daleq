package main

import "strings"

// wantsHelp reports whether a command's arguments ask for help (-h, -help or --help before any "--"). It is checked
// before the command runs: commands that take no flags (prune, doctor, stop…) would otherwise do their work.
func wantsHelp(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "-help", "--help":
			return true
		}
	}
	return false
}

// commandHelp is the part of the usage text about one command: its lines, plus the submit flags for submit and
// run. ok is false for a command the usage text does not describe.
func commandHelp(cmd string) (text string, ok bool) {
	switch cmd {
	case "cluster":
		return clusterUsage, true
	case "ls":
		cmd = "list"
	case "log":
		cmd = "logs"
	}
	lines := strings.Split(usage, "\n")
	var out, flags []string
	inFlags := false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if strings.HasPrefix(l, "      -") { // the submit flags: from the first one up to the next command
			inFlags = true
		} else if strings.HasPrefix(l, "  daleq ") || strings.TrimSpace(l) == "" {
			inFlags = false
		}
		if inFlags {
			flags = append(flags, l)
			continue
		}
		f := strings.Fields(l)
		if !strings.HasPrefix(l, "  daleq ") || len(f) < 2 || f[1] != cmd {
			continue
		}
		out = append(out, l)
		// Its continuation lines are indented past the command column.
		for i+1 < len(lines) && strings.HasPrefix(lines[i+1], strings.Repeat(" ", 30)) {
			i++
			out = append(out, lines[i])
		}
	}
	if len(out) == 0 {
		return "", false
	}
	if cmd == "submit" || cmd == "run" {
		out = append(out, flags...)
	}
	return "usage:\n" + strings.Join(out, "\n") + "\n", true
}
