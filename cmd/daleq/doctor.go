package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/buildout"
	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/hook"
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
		bad("daleq is not on PATH: Claude Code starts the MCP server as `daleq mcp` and the hook calls `daleq`; without "+
			"it, /mcp shows daleq as failed (CONNECTION_CLOSED) and no daleq tools appear. Install it: %s. Then "+
			"restart Claude Code, or quit and reopen the Claude desktop app, which reads PATH only when it starts", installAdvice())
	} else if self, err := os.Executable(); err == nil && !samePath(p, self) {
		warn("the daleq on PATH is %s, not this binary (%s): the MCP server and the hook run that one", p, self)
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

	doctorBuilds(cl.Paths, ok, warn)

	res, err := cl.Call(server.Request{Op: server.OpPing})
	if err != nil {
		bad("daemon: %v (log: %s)", err, cl.Paths.DaemonLog())
		return 1, nil
	}
	daemon := server.VersionLine(res.Version, res.Schema, res.Build)
	if mine := server.VersionLine(server.Version, model.SchemaVersion, server.Build()); daemon != mine {
		warn("daemon runs %s, this binary is %s: a different build; %s to restart it on this one (running jobs carry on)",
			daemon, mine, stopAdvice(cl.Paths.PIDFile()))
	} else {
		ok("daemon %s on %s", daemon, cl.Paths.Socket())
	}
	if a := res.Awake; a != nil {
		switch a.State {
		case "held":
			ok("keep-awake: holding this machine for %s%s", a.Reason, awakeLimit())
		case "idle":
			ok("keep-awake: on; holds the machine while builds and tests run%s", awakeLimit())
		case "off":
			ok("keep-awake: off (keep_awake in config.json)")
		case "capped":
			warn("keep-awake: released after keep_awake_max_hours; work still active may stall if the machine sleeps")
		default:
			warn("keep-awake: cannot hold this machine awake: %s", a.Error)
		}
		if a.LastSleep != "" {
			ok("this machine %s", a.LastSleep)
		}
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

	if dir := claudeConfigDir(); dir != "" {
		hook, mcp := claudeSetup(dir)
		if hook {
			ok("Claude Code hook installed")
		} else {
			warn("no Claude Code hook found in %s: install the daleq plugin, or add `daleq hook pretooluse` as a PreToolUse hook for Bash", dir)
		}
		if mcp || projectMCP() {
			ok("Claude Code MCP server registered")
		} else {
			warn("no daleq MCP server registered with Claude Code in %s: install the daleq plugin, or `claude mcp add --scope user daleq -- daleq mcp`", dir)
		}
	}
	if line := hook.GuardStatus("."); line != "" {
		ok("%s", line)
	}
	if failed > 0 {
		return 1, nil
	}
	return 0, nil
}

// doctorBuilds reports the build output jobs left on this machine, and a disk that is running full.
func doctorBuilds(paths store.Paths, ok, warn func(format string, args ...any)) {
	gb := func(dirs []buildout.Dir) float64 {
		var n int64
		for _, d := range dirs {
			n += d.Bytes
		}
		return float64(n) / 1e9
	}
	tracked, unproven := buildout.Survey(paths)
	if len(tracked) > 0 {
		ok("build output of jobs: %.1f GB in %d folder(s); daleq removes it when unused (build_output_days, build_output_gb)",
			gb(tracked), len(tracked))
	}
	if len(unproven) > 0 {
		warn("build output daleq never removes, as it cannot tell that a job made it: %.1f GB in %d folder(s); "+
			"delete what you do not need:", gb(unproven), len(unproven))
		for i, d := range unproven {
			if i == 10 {
				warn("  … and %d more", len(unproven)-i)
				break
			}
			warn("  %.1f GB  %s", float64(d.Bytes)/1e9, d.Path)
		}
	}
	if low := buildout.LowDisk(paths.Root); low != "" {
		warn("the disk is nearly full: %s", low)
	}
}

// claudeConfigDir is Claude Code's configuration directory: $CLAUDE_CONFIG_DIR, or ~/.claude.
func claudeConfigDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".claude")
	}
	return ""
}

// mcpEntry matches an MCP server entry that runs daleq.
var mcpEntry = regexp.MustCompile(`"command"\s*:\s*"[^"]*daleq(\.exe)?"`)

// claudeSetup reports whether Claude Code's configuration in dir has the daleq hook and the daleq MCP server: in
// the user settings, the user's MCP servers (.claude.json, which sits in the home directory when dir is ~/.claude),
// or an installed plugin.
func claudeSetup(dir string) (hook, mcp bool) {
	for _, f := range []string{"settings.json", "settings.local.json"} {
		if data, err := os.ReadFile(filepath.Join(dir, f)); err == nil && strings.Contains(string(data), "daleq hook") {
			hook = true
		}
	}
	userJSON := filepath.Join(dir, ".claude.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		userJSON = filepath.Join(filepath.Dir(dir), ".claude.json")
	}
	if data, err := os.ReadFile(userJSON); err == nil && mcpEntry.Match(data) {
		mcp = true
	}
	_ = filepath.WalkDir(filepath.Join(dir, "plugins"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		switch d.Name() {
		case "hooks.json":
			if data, err := os.ReadFile(p); err == nil && strings.Contains(string(data), "daleq hook") {
				hook = true
			}
		case ".mcp.json", "plugin.json":
			if data, err := os.ReadFile(p); err == nil && mcpEntry.Match(data) {
				mcp = true
			}
		}
		if hook && mcp {
			return fs.SkipAll
		}
		return nil
	})
	return hook, mcp
}

// projectMCP reports whether the current directory's .mcp.json (a project-scoped server) runs daleq.
func projectMCP() bool {
	data, err := os.ReadFile(".mcp.json")
	return err == nil && mcpEntry.Match(data)
}

// samePath reports whether two paths name the same file, through symlinks.
func samePath(a, b string) bool {
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	if fa, err := os.Stat(a); err == nil {
		if fb, err := os.Stat(b); err == nil {
			return os.SameFile(fa, fb)
		}
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// installAdvice says how to get daleq onto PATH on this OS.
func installAdvice() string {
	if runtime.GOOS == "windows" {
		return "download daleq_windows_amd64.exe or daleq_windows_arm64.exe from the GitHub releases, rename it to daleq.exe " +
			"and put it in a directory on PATH (or `go build -o DIR\\daleq.exe ./cmd/daleq` from a checkout, DIR being on PATH)"
	}
	return "/daleq-setup in Claude Code, scripts/install-release.sh, or scripts/install.sh from a checkout; then add ~/.local/bin to PATH"
}

// stopAdvice says how to stop the daemon whose pid is in pidFile on this OS.
func stopAdvice(pidFile string) string {
	pid := "PID"
	if data, err := os.ReadFile(pidFile); err == nil {
		if p := strings.TrimSpace(string(data)); p != "" {
			pid = p
		}
	}
	if runtime.GOOS == "windows" {
		return "stop it (taskkill /F /PID " + pid + ", or in PowerShell Stop-Process -Id " + pid + ")"
	}
	return "stop it (kill " + pid + ")"
}

// awakeLimit names what keep-awake cannot do on this OS.
func awakeLimit() string {
	switch runtime.GOOS {
	case "darwin":
		return " (closing the lid still sleeps the Mac)"
	case "linux":
		return " (closing the lid may still suspend)"
	case "windows":
		return " (Modern Standby on battery may still sleep)"
	}
	return ""
}
