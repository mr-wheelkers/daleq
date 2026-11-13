package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/mr-wheelkers/daleq/internal/projinit"
)

// initCmd prepares a project for daleq: .daleq.toml, CLAUDE.md, .gitignore and Claude Code's hook, skill and MCP
// server (the plugin, enabled for the project).
func initCmd(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "")
	asJSON := fs.Bool("json", false, "")
	noPlugin := fs.Bool("no-plugin", false, "")
	noClaudeMD := fs.Bool("no-claude-md", false, "")
	noToml := fs.Bool("no-toml", false, "")
	pos, err := parse(fs, args)
	if err != nil || len(pos) > 1 {
		return 64, usageError{"usage: daleq init [DIR] [--dry-run] [--json] [--no-plugin] [--no-claude-md] [--no-toml]"}
	}
	dir, _ := os.Getwd()
	if len(pos) == 1 {
		dir = pos[0]
	}
	res, err := projinit.Plan(projinit.Options{Dir: dir, NoPlugin: *noPlugin, NoClaudeMD: *noClaudeMD, NoToml: *noToml})
	if err != nil {
		return 1, err
	}
	res.DryRun = *dry
	if !*dry {
		if err := projinit.Write(res); err != nil {
			return 1, err
		}
	}
	if *asJSON {
		return 0, printJSON(stdout, res)
	}
	verb := ""
	if *dry {
		verb = " (dry run: nothing written)"
	}
	fmt.Fprintf(stdout, "daleq init in %s%s\n", res.Root, verb)
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	for _, c := range res.Changes {
		what := c.What
		if c.Reason != "" {
			what += " (" + c.Reason + ")"
		}
		action := c.Action
		if *dry && (action == "created" || action == "updated") {
			action = "would be " + action
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", action, c.Path, what)
	}
	tw.Flush()
	for _, n := range res.Notes {
		fmt.Fprintf(stdout, "note: %s\n", n)
	}
	return 0, nil
}
