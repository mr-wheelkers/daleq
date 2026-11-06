package main

import (
	"fmt"
	"io"
	"sort"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/server"
)

func poolsCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	var res server.Response
	var err error
	asJSON := len(args) == 1 && args[0] == "--json"
	switch {
	case len(args) == 0 || asJSON:
		res, err = cl.Call(server.Request{Op: server.OpPools})
	case len(args) == 2 && args[0] == "reset":
		res, err = cl.Call(server.Request{Op: server.OpReset, Ref: args[1]})
	default:
		return 64, usageError{"usage: daleq pools [--json] | daleq pools reset POOL/SLOT"}
	}
	if err != nil {
		return 4, err
	}
	if asJSON {
		return 0, printJSON(stdout, res.Pools)
	}
	if len(res.Pools) == 0 {
		fmt.Fprintln(stdout, "no resource pools (plugins provide them; for your own devices see plugins.shell in the README)")
		return 0, nil
	}
	names := make([]string, 0, len(res.Pools))
	for name := range res.Pools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := res.Pools[name]
		for i, sl := range p.Slots {
			ref := fmt.Sprintf("%s/%d", name, i+1)
			if i < len(p.IDs) {
				ref += " (" + p.IDs[i] + ")"
			}
			line := fmt.Sprintf("%-28s %-8s", ref, sl.State)
			if sl.Job != "" {
				line += "  job " + sl.Job
			}
			if l := sl.Lease; l != nil {
				line += "  " + l.ID + "  " + leaseLine(*l)
			}
			if sl.Failures > 0 {
				line += fmt.Sprintf("  %d failed heal(s)", sl.Failures)
			}
			if sl.Note != "" {
				line += "  " + sl.Note
			}
			fmt.Fprintln(stdout, line)
		}
		for i := len(p.Recent) - 1; i >= 0; i-- {
			l := p.Recent[i]
			fmt.Fprintf(stdout, "  lease %s on %s/%d: %s\n", l.ID, l.Pool, l.Slot, leaseLine(*l))
		}
	}
	return 0, nil
}
