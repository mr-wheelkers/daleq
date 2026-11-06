package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/server"
)

const leaseUsage = "usage: daleq lease POOL [--holder ID] [--note TEXT] [--ttl SEC] [--lapse SEC] [--max SEC] [--wait SEC] [--json]" +
	" | daleq lease renew ID... | daleq lease ls [--json] | daleq release ID..."

// leaseCmd leases a pool slot to the calling agent, renews leases, or lists them.
func leaseCmd(cl client.Client, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 {
		switch args[0] {
		case "renew":
			return renewCmd(cl, args[1:], stdout, stderr)
		case "ls", "list":
			return leasesCmd(cl, args[1:], stdout)
		}
	}
	fs := flag.NewFlagSet("lease", flag.ContinueOnError)
	var r server.LeaseRequest
	fs.StringVar(&r.Holder, "holder", "", "")
	fs.StringVar(&r.Note, "note", "", "")
	fs.Float64Var(&r.TTLSec, "ttl", 0, "")
	fs.Float64Var(&r.LapseSec, "lapse", 0, "")
	fs.Float64Var(&r.MaxSec, "max", 0, "")
	wait := fs.Float64("wait", 0, "")
	asJSON := fs.Bool("json", false, "")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		return 64, usageError{leaseUsage}
	}
	r.Pool = pos[0]
	if r.Holder == "" {
		r.Holder = os.Getenv("CLAUDE_SESSION_ID")
	}
	res, err := cl.Call(server.Request{Op: server.OpLease, LeaseReq: &r, MaxWaitSec: *wait})
	if err != nil {
		var ce *client.Error
		if errors.As(err, &ce) && ce.Code == "busy" {
			fmt.Fprintf(stderr, "daleq: %v\n", err)
			return 75, nil // EX_TEMPFAIL: try again later
		}
		return 4, err
	}
	l := *res.Lease
	if *asJSON {
		return 0, printJSON(stdout, l)
	}
	fmt.Fprintf(stdout, "lease %s: %s/%d\n", l.ID, l.Pool, l.Slot)
	fmt.Fprintf(stdout, "%s=%s\n", l.EnvVar, l.SlotID)
	fmt.Fprintf(stdout, "renew: daleq lease renew %s (or any daleq call with DALEQ_LEASE=%s); quiet %s: queued jobs may take it; quiet %s: it ends; at most %s in all\n",
		l.ID, l.ID, compactDur(secDur(l.TTLSec)), compactDur(secDur(l.LapseSec)), compactDur(secDur(l.MaxSec)))
	fmt.Fprintf(stdout, "release: daleq release %s (the slot is healed before its next use)\n", l.ID)
	return 0, nil
}

func secDur(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func renewCmd(cl client.Client, ids []string, stdout, stderr io.Writer) (int, error) {
	if len(ids) == 0 {
		return 64, usageError{leaseUsage}
	}
	res, err := cl.Call(server.Request{Op: server.OpRenew, Leases: ids})
	for _, l := range res.Leases {
		fmt.Fprintf(stdout, "lease %s: %s/%d renewed; ends %s unless renewed\n", l.ID, l.Pool, l.Slot, untilText(l.EndsAt))
	}
	if err != nil {
		var ce *client.Error
		if errors.As(err, &ce) && ce.Code == "not_found" {
			fmt.Fprintf(stderr, "daleq: %v\n", err)
			return 1, nil // gone: lapsed, reclaimed or released
		}
		return 4, err
	}
	return 0, nil
}

func untilText(t *time.Time) string {
	if t == nil {
		return "?"
	}
	return "in " + compactDur(time.Until(*t))
}

func releaseCmd(cl client.Client, ids []string, stdout io.Writer) (int, error) {
	if len(ids) == 0 {
		return 64, usageError{"usage: daleq release ID..."}
	}
	for _, id := range ids {
		res, err := cl.Call(server.Request{Op: server.OpRelease, Ref: id})
		if err != nil {
			return 4, err
		}
		l := res.Lease
		fmt.Fprintf(stdout, "lease %s: %s/%d %s; held %s, active %s; slot %s\n", l.ID, l.Pool, l.Slot, l.End,
			compactDur(secDur(l.HeldSec)), compactDur(secDur(l.ActiveSec)), l.SlotState)
	}
	return 0, nil
}

func leasesCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	asJSON := len(args) == 1 && args[0] == "--json"
	if len(args) > 0 && !asJSON {
		return 64, usageError{leaseUsage}
	}
	res, err := cl.Call(server.Request{Op: server.OpLeases})
	if err != nil {
		return 4, err
	}
	if asJSON {
		return 0, printJSON(stdout, res.Leases)
	}
	if len(res.Leases) == 0 {
		fmt.Fprintln(stdout, "no leases")
	}
	for _, l := range res.Leases {
		fmt.Fprintln(stdout, l.ID+"  "+fmt.Sprintf("%s/%d", l.Pool, l.Slot)+"  "+leaseLine(l))
	}
	return 0, nil
}

// leaseLine is a lease's meters and holder, live or ended (without its id and slot).
func leaseLine(l server.Lease) string {
	parts := []string{"held " + compactDur(secDur(l.HeldSec)), "active " + compactDur(secDur(l.ActiveSec))}
	if l.EndedAt == nil {
		idle := "idle " + compactDur(secDur(l.IdleSec))
		if l.Reclaim {
			idle += " (reclaimable)"
		}
		parts = append(parts, idle, "ends "+untilText(l.EndsAt))
	} else {
		parts = append(parts, l.End)
	}
	parts = append(parts, "holder "+holderText(l.Holder))
	if l.Note != "" {
		parts = append(parts, l.Note)
	}
	return strings.Join(parts, "  ")
}

func holderText(h string) string {
	if h == "" {
		return "(no session id)"
	}
	return h
}
