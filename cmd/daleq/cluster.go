package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

const clusterUsage = `usage:
  daleq cluster init [--listen ADDR] [--advertise HOST[:PORT]] [--id ID]   make this machine the coordinator
  daleq cluster token [--ttl 1h]                       a new one-time join command (coordinator)
  daleq cluster join ADDR TOKEN --ca FINGERPRINT [--id ID]   join this machine as a node
  daleq cluster status [--json]                        role, coordinator, nodes
  daleq cluster remove NODE                            stop accepting a node's certificate (coordinator)
  daleq cluster leave                                  forget this machine's membership (node)
  daleq cluster backup-ca DIR                          copy the CA key out, for move-coordinator --force`

func clusterCmd(paths store.Paths, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 64, usageError{clusterUsage}
	}
	switch args[0] {
	case "init":
		fs := flag.NewFlagSet("cluster init", flag.ContinueOnError)
		listen := fs.String("listen", fmt.Sprintf(":%d", cluster.DefaultPort), "address to listen on")
		advertise := fs.String("advertise", "", "host other machines dial (default: this hostname)")
		id := fs.String("id", server.LocalNodeID(), "this machine's node id")
		if _, err := parse(fs, args[1:]); err != nil {
			return 64, err
		}
		cfg, err := cluster.Init(paths, *id, *listen, *advertise)
		if err != nil {
			return 4, err
		}
		fmt.Fprintf(stdout, "this machine (%s) now coordinates a cluster; it listens on %s\n", cfg.NodeID, cfg.Listen)
		restartDaemon(paths, stderr)
		return printJoin(paths, cfg, time.Hour, stdout)
	case "token":
		fs := flag.NewFlagSet("cluster token", flag.ContinueOnError)
		ttl := fs.Duration("ttl", time.Hour, "how long the token works")
		if _, err := parse(fs, args[1:]); err != nil {
			return 64, err
		}
		cfg, err := cluster.Load(paths)
		if err != nil || cfg.Role != cluster.Coordinator {
			return 64, usageError{"daleq cluster token runs on the coordinator"}
		}
		return printJoin(paths, cfg, *ttl, stdout)
	case "join":
		fs := flag.NewFlagSet("cluster join", flag.ContinueOnError)
		ca := fs.String("ca", "", "the CA fingerprint printed with the join command")
		id := fs.String("id", server.LocalNodeID(), "this machine's node id")
		pos, err := parse(fs, args[1:])
		if err != nil || len(pos) != 2 || *ca == "" {
			return 64, usageError{"usage: daleq cluster join ADDR TOKEN --ca FINGERPRINT [--id ID]"}
		}
		if _, err := cluster.Load(paths); err == nil {
			return 4, fmt.Errorf("%s is already part of a cluster (daleq cluster leave first)", paths.Root)
		}
		if err := cluster.Join(paths, pos[0], pos[1], *ca, *id); err != nil {
			return 4, err
		}
		fmt.Fprintf(stdout, "joined the cluster at %s as node %s; jobs submitted here now go to the coordinator\n", pos[0], *id)
		restartDaemon(paths, stderr)
		return 0, nil
	case "status":
		asJSON := len(args) > 1 && args[1] == "--json"
		cfg, err := cluster.Load(paths)
		if errors.Is(err, cluster.ErrNoCluster) {
			fmt.Fprintln(stdout, "not part of a cluster (single machine): daleq cluster init, or daleq cluster join")
			return 0, nil
		}
		if err != nil {
			return 4, err
		}
		cl, err := client.ForHome(paths, true)
		if err != nil {
			return 4, err
		}
		res, err := cl.Call(server.Request{Op: server.OpNodes})
		if asJSON {
			out := map[string]any{"cluster": cfg, "nodes": res.Nodes}
			if err != nil {
				out["error"] = err.Error()
			}
			return 0, printJSON(stdout, out)
		}
		fmt.Fprintf(stdout, "role %s, node %s, coordinator %s, CA %s…\n", cfg.Role, cfg.NodeID, cfg.Coordinator, cfg.CAFingerprint[:16])
		if err != nil {
			return 4, fmt.Errorf("coordinator unreachable: %w", err)
		}
		return nodesCmd(cl, nil, stdout)
	case "remove":
		if len(args) != 2 {
			return 64, usageError{"usage: daleq cluster remove NODE"}
		}
		cfg, err := cluster.Load(paths)
		if err != nil || cfg.Role != cluster.Coordinator {
			return 64, usageError{"daleq cluster remove runs on the coordinator"}
		}
		if err := cluster.Deny(paths, args[1]); err != nil {
			return 4, err
		}
		fmt.Fprintf(stdout, "node %s removed: its certificate is refused from now on (its running jobs end orphaned when its lease lapses)\n", args[1])
		return 0, nil
	case "leave":
		if err := cluster.Leave(paths); err != nil {
			return 4, err
		}
		fmt.Fprintln(stdout, "left the cluster; this machine is a single-machine daleq again (ask the coordinator to `daleq cluster remove` it)")
		restartDaemon(paths, stderr)
		return 0, nil
	case "backup-ca":
		if len(args) != 2 {
			return 64, usageError{"usage: daleq cluster backup-ca DIR"}
		}
		files, err := cluster.BackupCA(paths, args[1])
		if err != nil {
			return 4, err
		}
		fmt.Fprintf(stdout, "wrote %s\nkeep them somewhere safe: whoever has the CA key can join machines to this cluster\n", strings.Join(files, ", "))
		return 0, nil
	}
	return 64, usageError{clusterUsage}
}

func printJoin(paths store.Paths, cfg cluster.Config, ttl time.Duration, stdout io.Writer) (int, error) {
	tok, exp, err := cluster.NewToken(paths, ttl)
	if err != nil {
		return 4, err
	}
	fmt.Fprintf(stdout, "on each machine to add, run (works once, until %s):\n\n  daleq cluster join %s %s --ca %s\n\n",
		exp.Local().Format("15:04"), cfg.Coordinator, tok, cfg.CAFingerprint)
	return 0, nil
}

// restartDaemon stops the running daemon, if any, so the next call starts one in the new role. Running jobs are
// not touched: they live under their own supervisors.
func restartDaemon(paths store.Paths, stderr io.Writer) {
	data, err := os.ReadFile(paths.PIDFile())
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	if err := p.Signal(syscall.SIGTERM); err == nil {
		fmt.Fprintln(stderr, "daleq: the daemon was restarted in its new role (running jobs keep going)")
	}
}
