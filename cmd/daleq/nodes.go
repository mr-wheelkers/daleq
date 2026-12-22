package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/capability"
	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// nodeCmd runs a node as its own process: it syncs with the daemon over the socket and runs the jobs it is given.
// It is for a daemon configured with no_local_node (a coordinator that runs nothing itself).
func nodeCmd(paths store.Paths, args []string, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	id := fs.String("id", server.LocalNodeID(), "node id")
	every := fs.Int("every-ms", 500, "sync interval")
	cpu := fs.Int("cpu-budget", runtime.NumCPU(), "CPU weight units this node offers")
	if _, err := parse(fs, args); err != nil {
		return 64, err
	}
	host, _ := os.Hostname()
	var cfg server.Config
	if err := store.ReadJSON(paths.Config(), &cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "daleq: %s: %v (using defaults)\n", paths.Config(), err)
	}
	agent := &server.NodeAgent{Paths: paths, Launch: launchSupervisor, Builds: cfg.WithDefaults().BuildLimits(),
		Info:  server.NodeInfo{ID: *id, Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH, CPUBudget: *cpu, Version: server.Version},
		Coord: client.Coordinator{Client: client.Client{Paths: paths}}, Every: time.Duration(*every) * time.Millisecond,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
		}}
	stop := make(chan struct{})
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	go func() { <-sigs; close(stop) }()
	agent.Logf("node %s syncing with %s (running jobs keep going if this stops)", *id, paths.Socket())
	agent.Run(stop)
	return 0, nil
}

func nodesCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	res, err := cl.Call(server.Request{Op: server.OpNodes})
	if err != nil {
		return 4, err
	}
	if len(args) == 1 && args[0] == "--json" {
		return 0, printJSON(stdout, res.Nodes)
	}
	if len(res.Nodes) == 0 {
		fmt.Fprintln(stdout, "no nodes have synced yet")
	}
	for _, n := range res.Nodes {
		state := fmt.Sprintf("synced %s ago", time.Since(n.LastSync).Round(time.Second))
		if n.Lost {
			state = "LOST (lease expired " + time.Since(n.LastSync).Round(time.Second).String() + " ago)"
		}
		fmt.Fprintf(stdout, "%-20s %s/%s  daleq %s  cpu %d  running %d  %s\n", n.ID, n.OS, n.Arch, n.Version, n.CPUBudget, n.Running, state)
		if len(n.Caps) > 0 {
			fmt.Fprintf(stdout, "%-20s has %s\n", "", strings.Join(capability.Sorted(n.Caps), ", "))
		}
		if n.FreeMB > 0 && n.MemoryMB > 0 && !n.Lost {
			fmt.Fprintf(stdout, "%-20s memory %d of %d MB free\n", "", n.FreeMB, n.MemoryMB)
		}
		if len(n.Tags) > 0 {
			fmt.Fprintf(stdout, "%-20s tags %s\n", "", strings.Join(n.Tags, ", "))
		}
		if a := n.Awake; a != nil && a.State != "idle" && a.State != "off" {
			line := "awake: " + a.State
			if a.Reason != "" {
				line += " for " + a.Reason
			}
			if a.Error != "" {
				line += " (" + a.Error + ")"
			}
			fmt.Fprintf(stdout, "%-20s %s\n", "", line)
		}
	}
	return 0, nil
}
