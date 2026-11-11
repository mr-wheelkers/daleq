package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/service"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// doctor checks the installation and the daemon, printing one line per check. Exit 0 when nothing failed.
func doctor(cl client.Client, stdout io.Writer) (int, error) {
	failed := 0
	ok := func(format string, args ...any) { fmt.Fprintf(stdout, "ok    "+format+"\n", args...) }
	warn := func(format string, args ...any) { fmt.Fprintf(stdout, "warn  "+format+"\n", args...) }
	bad := func(format string, args ...any) { failed++; fmt.Fprintf(stdout, "FAIL  "+format+"\n", args...) }

	ok("daleq %s", server.VersionLine(server.Version, model.SchemaVersion, server.Build()))
	if p, err := exec.LookPath("daleq"); err != nil {
		bad("daleq is not on PATH: Claude Code starts the MCP server as `daleq mcp` and the hook calls `daleq`; without " +
			"it, /mcp shows daleq as failed (CONNECTION_CLOSED) and no daleq tools appear. Install it on PATH " +
			"(scripts/install.sh, then add ~/.local/bin to PATH; on Windows a folder in your user PATH), then " +
			"restart Claude Code, or quit and reopen the Claude desktop app, which reads PATH only when it starts")
	} else {
		ok("on PATH: %s", p)
	}
	root := cl.Paths.Root
	if err := cl.Paths.Ensure(); err != nil {
		bad("home %s: %v", root, err)
		return 1, nil
	}
	v, virt := store.Virtualized(root)
	if virt {
		bad("home: %v. Set DALEQ_HOME to a folder outside AppData, for example %s", v, store.SuggestedHome())
	} else {
		ok("home %s", root)
	}
	if legacy := store.LegacyHome(); legacy == "" || os.Getenv("DALEQ_HOME") != "" {
		// an explicit home, or an OS where it never moved
	} else if legacy == root {
		warn("daleq's home is still in the old place, %s, under AppData (the Claude desktop app cannot reach its daemon): "+
			"it moves to %s once no daemon or job runs in it", legacy, store.SuggestedHome())
	} else if lv, lvirt := store.Virtualized(legacy); lvirt {
		warn("%s is a leftover of an older daleq started by %s (really %s); it is not used, and can be deleted",
			legacy, lv.Package, lv.Backing)
	} else if store.LegacyLauncherOnly() {
		warn("the service still starts from an older daleq's launcher in %s: run `daleq service install` again", legacy)
	}
	if dir, under := cl.Paths.SocketInAppData(); under && !virt {
		warn("socket %s is under %s: processes started by a packaged app (the Claude desktop app) cannot use a unix "+
			"socket there; set DALEQ_HOME outside AppData, for example %s", cl.Paths.Socket(), dir, store.SuggestedHome())
	}
	if sock := cl.Paths.Socket(); len(sock) > store.MaxSocketPath {
		bad("DALEQ_SOCKET is %d bytes, over the ~104 unix limit: set a shorter path (%s)", len(sock), sock)
	} else if cl.Paths.SocketIsFallback() {
		ok("socket %s (the home path is too long for one)", sock)
	}
	var size int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				size += fi.Size()
			}
		}
		return nil
	})
	if size > 5<<30 {
		warn("home uses %.1f GB: `daleq prune`, or lower retain_days in config.json", float64(size)/(1<<30))
	} else {
		ok("home uses %.1f MB", float64(size)/(1<<20))
	}

	res, err := cl.Call(server.Request{Op: server.OpPing})
	if err != nil {
		bad("daemon: %v (log: %s)", err, cl.Paths.DaemonLog())
		return 1, nil
	}
	daemon := server.VersionLine(res.Version, res.Schema, res.Build)
	if mine := server.VersionLine(server.Version, model.SchemaVersion, server.Build()); daemon != mine {
		warn("daemon runs %s, this binary is %s: a different build; stop it (kill $(cat %q)) to restart on this one",
			daemon, mine, cl.Paths.PIDFile())
	} else {
		ok("daemon %s on %s", daemon, cl.Paths.Socket())
	}
	if pr, err := cl.Call(server.Request{Op: server.OpPools}); err == nil {
		for name, p := range pr.Pools {
			for i, sl := range p.Slots {
				if sl.State == plugin.SlotBroken {
					bad("pool slot %s/%d is broken after %d failed heals: %s (fix it, then: daleq pools reset %s/%d)", name, i+1, sl.Failures, sl.Note, name, i+1)
				}
				if l := sl.Lease; l != nil {
					if l.Reclaim {
						warn("lease %s on %s/%d: %s (queued jobs may reclaim it)", l.ID, name, i+1, leaseLine(*l))
					} else {
						ok("lease %s on %s/%d: %s", l.ID, name, i+1, leaseLine(*l))
					}
				}
			}
			for _, l := range p.Recent {
				if strings.HasPrefix(l.End, "lapsed") || strings.HasPrefix(l.End, "expired") || strings.HasPrefix(l.End, "reclaimed") {
					warn("lease %s on %s/%d: %s (holders should release what they no longer use: daleq release ID)", l.ID, l.Pool, l.Slot, leaseLine(*l))
				}
			}
		}
	}
	if installed, line, err := service.Default().Status(); err == nil && installed {
		ok("service: %s", line)
	}
	list, err := cl.Call(server.Request{Op: server.OpList, All: true})
	if err == nil {
		counts := map[model.State]int{}
		quiet := 0
		for _, v := range list.Jobs {
			counts[v.State]++
			if v.State == model.Running && v.LastOutputAt != nil && time.Since(*v.LastOutputAt) > 5*time.Minute {
				quiet++
			}
		}
		var parts []string
		for _, s := range []model.State{model.Queued, model.Running, model.Ready, model.Succeeded, model.Failed,
			model.TimedOut, model.IdleKilled, model.Cancelled, model.Orphaned} {
			if counts[s] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
			}
		}
		if len(parts) == 0 {
			parts = []string{"none"}
		}
		ok("jobs: %s", strings.Join(parts, ", "))
		if quiet > 0 {
			warn("%d running job(s) without output for over 5 min (the idle watchdog ends them at their idle_timeout)", quiet)
		}
		if counts[model.Orphaned] > 0 {
			warn("%d orphaned job(s): a supervisor died (machine sleep/reboot, or killed); rerun them", counts[model.Orphaned])
		}
	}

	if home, err := os.UserHomeDir(); err == nil {
		found := false
		for _, f := range []string{".claude/settings.json", ".claude/settings.local.json"} {
			if data, err := os.ReadFile(filepath.Join(home, f)); err == nil && strings.Contains(string(data), "daleq hook") {
				found = true
			}
		}
		_ = filepath.WalkDir(filepath.Join(home, ".claude", "plugins"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() == "hooks.json" {
				if data, err := os.ReadFile(p); err == nil && strings.Contains(string(data), "daleq hook") {
					found = true
					return fs.SkipAll
				}
			}
			return nil
		})
		if found {
			ok("Claude Code hook installed")
		} else {
			warn("no Claude Code hook found: install the daleq plugin, or add `daleq hook pretooluse` as a PreToolUse hook for Bash")
		}
	}
	if failed > 0 {
		return 1, nil
	}
	return 0, nil
}
