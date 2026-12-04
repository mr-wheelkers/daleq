package main

import (
	"fmt"
	"io"
	"os"

	"github.com/mr-wheelkers/daleq/internal/service"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func serviceCmd(paths store.Paths, args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 64, usageError{"usage: daleq service install|uninstall|status"}
	}
	m := service.Default()
	switch args[0] {
	case "install":
		exe, err := service.ResolveExe()
		if err != nil {
			return 1, err
		}
		if err := paths.Ensure(); err != nil {
			return 1, err
		}
		file, err := m.Install(service.Spec{Exe: exe, Home: os.Getenv("DALEQ_HOME"), Path: os.Getenv("PATH"),
			LogFile: paths.DaemonLog()})
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "installed %s\nthe service runs %s serve --standby: it takes over from a daemon started on demand when that one exits\n", file, exe)
		if m.ServesHome(paths.Root) {
			// macOS ties a daemon started on demand to the app that started it, for Local Network access: hand
			// over to launchd now rather than when that app quits and the daemon loses the network.
			pid, err := handOver(paths, m.PID())
			if err != nil {
				fmt.Fprintf(stdout, "note: could not hand over to the service (%v); `daleq stop` does\n", err)
			} else if pid != 0 {
				fmt.Fprintf(stdout, "stopped the daemon started on demand (pid %d): the service runs it now; running jobs keep going\n", pid)
			}
		}
	case "uninstall":
		file, err := m.Uninstall()
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "removed %s; the daemon stopped (running jobs continue) and starts on demand again\n", file)
	case "status":
		_, line, err := m.Status()
		if err != nil {
			return 1, err
		}
		fmt.Fprintln(stdout, line)
	default:
		return 64, usageError{"usage: daleq service install|uninstall|status"}
	}
	return 0, nil
}
