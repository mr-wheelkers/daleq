package main

import (
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/pool"
	"github.com/mr-wheelkers/daleq/internal/server"
)

func poolsCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	var res server.Response
	var err error
	switch {
	case len(args) == 0 || (len(args) == 1 && args[0] == "--json"):
		res, err = cl.Call(server.Request{Op: server.OpPools})
	case len(args) == 2 && args[0] == "reset":
		res, err = cl.Call(server.Request{Op: server.OpReset, Ref: args[1]})
	default:
		return 64, usageError{"usage: taskd pools [--json] | taskd pools reset POOL/SLOT"}
	}
	if err != nil {
		return 4, err
	}
	if len(args) == 1 {
		return 0, printJSON(stdout, res.Slots)
	}
	if len(res.Slots) == 0 {
		fmt.Fprintln(stdout, "no pools (configure them under \"pools\" in config.json)")
		return 0, nil
	}
	for _, s := range res.Slots {
		line := fmt.Sprintf("%-24s %-8s %s", s.Pool+"/"+s.ID, s.State, time.Since(s.Since).Round(time.Second))
		switch s.State {
		case pool.Busy:
			line += "  job " + s.Job
		case pool.Dirty, pool.Broken:
			if s.LastError != "" {
				line += fmt.Sprintf("  %d failed heal(s): %s", s.HealFailures, s.LastError)
			}
		}
		fmt.Fprintln(stdout, line)
	}
	return 0, nil
}

func sortedNames(m map[string][]string) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
