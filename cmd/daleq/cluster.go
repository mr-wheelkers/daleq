package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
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
  daleq cluster token [--ttl 1h] [--for NODE]          a new one-time join command (coordinator); --for
                                                       re-admits NODE, replacing its certificate
  daleq cluster join ADDR TOKEN --ca FINGERPRINT [--id ID]   join this machine as a node
  daleq cluster status [--json]                        role, coordinator, nodes
  daleq cluster remove NODE                            revoke a node's certificates (coordinator)
  daleq cluster leave                                  forget this machine's membership (node)
  daleq cluster update [TAG] [--node NODE]... [--yes] [--dry-run] [--timeout SEC]
                                                       install a release (the newest, or TAG) on every machine, or
                                                       the nodes named: the coordinator downloads and checks the
                                                       binaries, each node takes its own from it and restarts its
                                                       daemon; the coordinator goes last. Asks first (coordinator)
  daleq cluster backup-ca DIR                          copy the CA key out, for move-coordinator --force
  daleq cluster move-coordinator NODE [--advertise HOST:PORT]   hand the coordinator role to a node (on the coordinator)
  daleq cluster move-coordinator NODE --force --ca-key FILE     take the role over here from the last state,
                                                       when the coordinator is gone for good (on NODE)`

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
		return printJoin(paths, cfg, time.Hour, "", stdout)
	case "token":
		fs := flag.NewFlagSet("cluster token", flag.ContinueOnError)
		ttl := fs.Duration("ttl", time.Hour, "how long the token works")
		forNode := fs.String("for", "", "re-admit this node id: the token works only for it and replaces its certificate")
		if _, err := parse(fs, args[1:]); err != nil {
			return 64, err
		}
		cfg, err := cluster.Load(paths)
		if err != nil || cfg.Role != cluster.Coordinator {
			return 64, usageError{"daleq cluster token runs on the coordinator"}
		}
		return printJoin(paths, cfg, *ttl, *forNode, stdout)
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
		fmt.Fprintf(stdout, "node %s removed: its certificates are revoked and its name refused from now on (its running jobs end orphaned when its lease lapses; daleq cluster token --for %s lets it back)\n", args[1], args[1])
		return 0, nil
	case "leave":
		// Jobs running here were the cluster's: no coordinator counts them once this home leaves.
		stopped := 0
		if cfg, err := cluster.Load(paths); err == nil && cfg.Role == cluster.Node {
			stopped = server.StopLocalJobs(paths)
		}
		if err := cluster.Leave(paths); err != nil {
			return 4, err
		}
		fmt.Fprintln(stdout, "left the cluster; this machine is a single-machine daleq again (ask the coordinator to `daleq cluster remove` it)")
		if stopped > 0 {
			fmt.Fprintf(stdout, "stopped %d job(s) the cluster ran here\n", stopped)
		}
		restartDaemon(paths, stderr)
		return 0, nil
	case "move-coordinator":
		fs := flag.NewFlagSet("cluster move-coordinator", flag.ContinueOnError)
		advertise := fs.String("advertise", "", "host:port the new coordinator is reached at")
		force := fs.Bool("force", false, "the coordinator is gone: take the role over on this node from its last state")
		caKey := fs.String("ca-key", "", "with --force: the CA key from daleq cluster backup-ca")
		pos, err := parse(fs, args[1:])
		if err != nil || len(pos) != 1 {
			return 64, usageError{"usage: daleq cluster move-coordinator NODE [--advertise HOST:PORT] | NODE --force --ca-key FILE"}
		}
		cfg, err := cluster.Load(paths)
		if err != nil {
			return 4, err
		}
		if *force {
			return forceTakeOver(paths, cfg, pos[0], *advertise, *caKey, stdout, stderr)
		}
		if cfg.Role != cluster.Coordinator {
			return 64, usageError{"run move-coordinator on the coordinator (or --force on the node taking over)"}
		}
		cl := client.Client{Paths: paths, AutoStart: true}
		if _, err := cl.Call(server.Request{Op: server.OpMove, Move: &server.MoveRequest{Node: pos[0], Advertise: *advertise}}); err != nil {
			return 4, err
		}
		fmt.Fprintf(stdout, "handing the coordinator role to %s: it takes the state with its next sync; nodes follow it, and this machine becomes one of its nodes. Running jobs keep running.\n", pos[0])
		return 0, nil
	case "update":
		return clusterUpdate(paths, args[1:], stdout, stderr)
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

func printJoin(paths store.Paths, cfg cluster.Config, ttl time.Duration, node string, stdout io.Writer) (int, error) {
	tok, exp, err := cluster.NewToken(paths, ttl, node)
	if err != nil {
		return 4, err
	}
	if node != "" {
		fmt.Fprintf(stdout, "on %s, run (works once, until %s; its earlier certificates stop working when it joins):\n\n  daleq cluster join %s %s --ca %s --id %s\n\n",
			node, exp.Local().Format("15:04"), cfg.Coordinator, tok, cfg.CAFingerprint, node)
		return 0, nil
	}
	fmt.Fprintf(stdout, "on the machine to add, run (works once, until %s; every node needs an id of its own):\n\n  daleq cluster join %s %s --ca %s\n\n",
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
	err = p.Signal(syscall.SIGTERM)
	if err != nil {
		err = p.Kill() // Windows has no SIGTERM; jobs live under their own supervisors either way
	}
	if err == nil {
		fmt.Fprintln(stderr, "daleq: the daemon was restarted in its new role (running jobs keep going)")
	}
}

// forceTakeOver makes this node the coordinator from the last state snapshot it kept, with the CA key from a
// backup: for a coordinator that is gone for good. The other nodes find it among their peers once theirs has
// been quiet for a while.
func forceTakeOver(paths store.Paths, cfg cluster.Config, node, advertise, caKey string, stdout, stderr io.Writer) (int, error) {
	if cfg.Role != cluster.Node || cfg.NodeID != node {
		return 64, usageError{fmt.Sprintf("run --force on the node that takes over (this machine is %s, %s)", cfg.NodeID, cfg.Role)}
	}
	if caKey == "" {
		return 64, usageError{"--force needs --ca-key FILE (from daleq cluster backup-ca on the old coordinator)"}
	}
	state, err := os.Open(cluster.StateFile(paths))
	if err != nil {
		return 4, fmt.Errorf("no state snapshot on this node (%v): it gets one from the coordinator every few minutes", err)
	}
	defer state.Close()
	if err := server.TakeOver(paths, state); err != nil {
		return 4, err
	}
	if err := cluster.InstallCAKey(paths, caKey); err != nil {
		return 4, err
	}
	if advertise == "" {
		_, port, _ := net.SplitHostPort(cfg.Coordinator)
		if port == "" {
			port = strconv.Itoa(cluster.DefaultPort)
		}
		host, _ := os.Hostname()
		advertise = net.JoinHostPort(host, port)
	}
	if err := cluster.IssueServer(paths, cfg.NodeID); err != nil {
		return 4, err
	}
	_, port, _ := net.SplitHostPort(advertise)
	if err := cluster.Save(paths, cluster.Config{Role: cluster.Coordinator, NodeID: cfg.NodeID, Coordinator: advertise,
		Listen: ":" + port, CAFingerprint: cfg.CAFingerprint}); err != nil {
		return 4, err
	}
	restartDaemon(paths, stderr)
	fmt.Fprintf(stdout, "%s coordinates now, from the state of its last snapshot, at %s. Nodes find it once their coordinator has been quiet past twice lease_sec; jobs they run are adopted when they report.\n", node, advertise)
	return 0, nil
}
