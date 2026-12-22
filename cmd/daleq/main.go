// Command daleq is a local task runner for coding agents: submit commands, get an id back at once, and read
// status, output and results later, while a daemon runs them under watchdogs and keeps every outcome on disk.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mr-wheelkers/daleq/internal/awake"
	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/hook"
	"github.com/mr-wheelkers/daleq/internal/mcp"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/project"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/voice"
)

const usage = `daleq — run long commands for agents without blocking them

  daleq submit [flags] -- CMD...    queue a command; prints its id (or waits with --wait)
  daleq wait ID                     wait for a submitted job: exit 6 = still running, run it again. Use this, not a
                                     loop over daleq status
  daleq run TASK [flags] [-- ARGS]  run a task of the project's .daleq.toml and wait for it (submit --wait --task;
                                     ARGS are appended to its command)
  daleq tasks [--json]              list the project's tasks
  daleq init [DIR] [--dry-run] [--json] [--no-plugin] [--no-claude-md] [--no-toml]
                                    prepare a project: a starter .daleq.toml (its build and test commands as tasks),
                                    a daleq section in CLAUDE.md, .daleq.local.toml in .gitignore, and the daleq
                                    plugin (hooks, skill, MCP server, job events monitor) enabled in
                                    .claude/settings.json; --no-plugin writes the hooks (PreToolUse and Stop), the
                                    skill and .mcp.json into the project instead, without the monitor. Never
                                    rewrites an existing .daleq.toml; running it again changes nothing
      --task NAME         run a task of the project's .daleq.toml (daleq tasks lists them); CMD is appended to it
      --kind cpu|io       pool: cpu (builds, tests; weighted) or io (downloads, servers, polling)
      --weight N          CPU budget units (default 1)          --priority N   higher first
      --key K             idempotency key ("-" = none; default: cmd+cwd+env, plus the source fingerprint)
      --force             rerun even if the key matches a finished success
      --reuse-on GLOB     reuse a finished success while the files matching GLOB are unchanged, whatever else in
                          the tree changed (repeatable; relative to the cwd; ** crosses directories). Default:
                          the whole tree. A GLOB that matches no file: the whole tree again, with a note
      --timeout SEC       wall clock (default 1800)             --idle-timeout SEC  no output → killed (default 600, 0 = off)
      --fail-on RE        output regex that ends the job as failed
      --ok-exit N[,N]     exit codes besides 0 that mean success (e.g. 77 = skipped); repeatable
      --pass-env NAME     give the job this variable of the submitting shell (repeatable; PREFIX* for all with
                          the prefix). Jobs inherit the daemon's environment, not this shell's; submit notes
                          exported variables the job won't get
      --no-pipefail       a pipeline's status is its last command's (default: any failing command fails it)
      --ready-on RE       output regex that marks the job ready (keeps running). Without --timeout a server
                          runs until it is not needed: after an hour daleq asks the submitting session (KEEP or
                          STOP; daleq keep), and stops it 15 minutes after an unanswered question
      --ready-http URL    ready when a GET of URL answers 2xx or 3xx (http://localhost:3000/health)
      --ready-tcp HOST:PORT  ready when the port accepts a connection (localhost:5432)
      --ready-cmd CMD     ready when CMD exits 0 (pg_isready); run by the job's shell in its directory, 10 s each try
                          Ready probes are polled (every 0.25 s at first, slowing to 3 s) while the job runs, and
                          make it a server like --ready-on; with several checks the first to pass counts.
                          URL and HOST must be this machine unless config.json names the host (ready_hosts)
      --check-in SEC      ask whether the job is still needed every SEC of running (0 = never; default 3600 for
                          a --ready-on or ready probe job without --timeout, else 0)
      --lock NAME[:shared][:cluster]  named lock, repeatable (cluster: one holder across all machines)
      --env K=V           repeatable
      --needs CAP[>=VER]  capability on the machine, repeatable (e.g. go>=1.23, docker, xcode)
      --os OS  --arch ARCH  --node NODE  --tag TAG  --memory MB    where it may run
      --here              run on this machine only (no snapshot of the source for another machine)
      --if-node-up        fail at once when every node that could run the job is not reporting (--node N while N
                          is off), instead of waiting for it to come back
      --keep-awake / --no-keep-awake   hold the machine awake while the job is active, or never (default: builds
                          and tests do, servers and io jobs without outputs don't; keep_awake in config.json)
      --shell SH          sh, bash, cmd, powershell or pwsh (default: sh, cmd.exe on Windows); places it on a node that has it
      --output PATH       keep a path or glob (relative to the cwd) when the job succeeds, repeatable
      --after REF         start only after that job succeeded (cancelled if it fails), repeatable
      --input REF:OUTPUT[:DIR]  unpack another job's output into the cwd (or DIR) first; implies --after
      --resource POOL[:N] lease N slots of a plugin's pool (daleq pools lists them)
      --notify CMD        run when the job ends (env DALEQ_ID, DALEQ_STATE, DALEQ_EXIT, …), retried with backoff;
                          "claude" = resume --session headlessly with a one-line report
      --plugin NAME --args JSON   run a plugin's job type instead of CMD (e.g. --plugin ios --args '{"kind":"unit"}')
      --cwd DIR  --label TEXT  --session ID  --wait  --until-ready  --max-wait SEC  --json
      --quiet, -q         with --wait: only the state line and the last lines of output
      -qq                 with --wait: only the state line on success (plus a warning if the output looks like a
                          failure) and the test runner's summary line when it printed one (go, pytest, dotnet,
                          cargo, jest, vitest, gtest, ctest, mocha, rspec); the last lines too when it did not succeed
      --summary RE        with -q/-qq: the last run of output lines matching RE (RE2) instead of the built-in ones
  daleq status [REF] [--json | --state]   one job (REF = id, key, or a unique part of an id), with the end of its
                                     output; without REF: list. --state: only the state, one word (queued, running,
                                     ready, succeeded, failed, timed_out, idle_killed, cancelled, orphaned), and the
                                     exit code of daleq wait (0 succeeded … 6 still running)
  daleq list [--all] [--limit N] [--label TEXT] [--json]   labels show in full; --label: only those containing TEXT
                                     shows every active job and the --limit (default 10) newest finished ones, also
                                     with --json; --all: every job the daemon keeps (retain_days)
  daleq wait REF [--max-wait SEC] [--until-ready] [--json | -q | -qq] [--summary RE]
                                     hands back when the job ends, or after --max-wait with exit 6; for a longer
                                     job run it again
  daleq logs REF [--tail N | --offset N | --grep RE [-C N | -B N | -A N] [--offset N]] [--since WHEN]
                                     [--until WHEN] [--follow [--max-wait SEC]]
                                     --grep RE: only the matching lines, as "OFFSET: line". -C, -B, -A N: also N lines
                                     around, before or after each match (at most 100; --context N is -C N), as
                                     "OFFSET- line"; groups that touch are one, "--" stands between the others.
                                     --since, --until: only the output written in that time, to the second. WHEN is 2m
                                     (two minutes ago), +2m (two minutes after the job started), 12:03 or 12:03:05 (that
                                     time of day while the job ran) or a full time (2026-11-19T12:03:00Z; without a zone:
                                     local). Output written by a daleq older than these two has no times: they refuse it.
  daleq cancel REF
  daleq keep REF                     a job daleq asks about (--check-in) is still needed: it runs on, asked again later
  daleq pools [--json]               resource pools of plugins and the state of each slot
  daleq pools reset POOL/SLOT        heal a slot again (e.g. a broken one after you fixed it)
  daleq lease POOL [--wait SEC] [--holder ID] [--note TEXT] [--ttl SEC] [--lapse SEC] [--max SEC] [--json]
                                     lease a slot to yourself (interactive device work); prints the lease id and
                                     DALEQ_SLOT_<POOL>=<slot id>. Your calls renew it: daleq lease renew ID, or any
                                     daleq call with DALEQ_LEASE=ID. Quiet past --ttl (default 120s) queued jobs may
                                     reclaim it; quiet past --lapse (900s) or held past --max (2h) it ends. Exit 75:
                                     no slot free within --wait.
  daleq release ID...                end a lease; the slot is healed before its next use
  daleq leases [--json]              live leases and recent ones: holder, time held, time active, idle
  daleq nodes [--json]               the nodes that run jobs and when each last synced
  daleq fetch REF [OUTPUT] [--to DIR]  unpack a finished job's kept outputs here (or into DIR)
  daleq cluster init|token|join|status|remove|leave|backup-ca
                                     one queue across machines (daleq cluster for details)
  daleq top [--once] [--every SEC] [--recent N]
                                     live panel: nodes, running and queued jobs, pools, recent outcomes
                                     (Ctrl-C quits; one frame when stdout is not a terminal)
  daleq watch [--scope auto|session|dir|all] [--session ID] [--cwd DIR] [--every SEC] [--waited] [-v]
                                     print one line per job event until stopped: a job ended (state, exit code,
                                     the watchdog's reason) or became ready (--ready-on matched or a ready probe
                                     passed; the line says which). auto: the jobs of this
                                     Claude Code session (--session, else CLAUDE_CODE_SESSION_ID) and the jobs
                                     submitted in this checkout (--cwd, else the working directory); session or
                                     dir: only those; all: every job. Nothing from before it started, and no
                                     result a wait call already returned (--waited: those too). Asks the daemon
                                     every 2 s (--every), never starts it, and keeps asking while it is away.
                                     -v, --verbose: say on stderr what is in scope. The plugin runs it as a monitor: each
                                     line reaches the live Claude Code session (DALEQ_WATCH=off: it reports nothing)
  daleq node [--id ID]               run a node as its own process (for a daemon with no_local_node)
  daleq prune                        remove finished jobs older than retain_days
  daleq doctor                       check the install, the daemon and the Claude Code hook
  daleq mcp                          MCP server on stdio (for Claude Code); starts the daemon when needed
  daleq hook pretooluse              Claude Code PreToolUse hook: send long/waiting Bash commands to daleq
                                     (DALEQ_HOOK=off, strict: background runs too, deny: never start one itself)
                                     and, where [guard] tests = true in .daleq.toml, keep existing tests as they
                                     are (only DALEQ_GUARD_TESTS=off in your environment puts tests in scope)
  daleq hook stop                    Claude Code Stop hook (verify gate): with [verify] tasks = ["test"] in
                                     .daleq.toml, the agent may not stop while one of those tasks fails
                                     (DALEQ_HOOK=off turns it off; DALEQ_VERIFY_WAIT=SEC: how long it waits, 240)
  daleq serve [--standby]            run the daemon in the foreground (normally started on demand); --standby
                                     waits for a running daemon to exit instead of failing
  daleq stop                         stop the daemon (after an update; the next call starts one on the new
                                     binary). Running jobs keep going under their supervisors
  daleq update [TAG] [--yes] [--dry-run] [--force]
                                     install a release on this machine (the newest, or TAG): downloads its binary,
                                     checks it (checksum; build provenance where gh is signed in), replaces this
                                     one and restarts the daemon. Asks first; without a terminal it needs --yes.
                                     daleq cluster update does this for every machine of a cluster
  daleq service install|uninstall|status
                                     keep the daemon always on as a launchd agent (macOS) or systemd user unit
                                     (Linux); optional, since any call starts the daemon anyway
  daleq home [--json]                show daleq's folder: where it keeps its jobs, and where jobs from other
                                     machines of a cluster build and are cleaned up after
  daleq home --disks [--json]        list this machine's disks, their free space and a folder on each
  daleq home PATH                    make PATH (a new or empty folder) daleq's folder: stops the daemon and moves
                                     the home there (caches are deleted, not moved). Nothing may be running
  daleq version

Exit codes of submit --wait / wait: 0 succeeded, 1 failed, 3 timed out or idle-killed, 4 orphaned / daemon
unreachable, 5 cancelled, 6 still running when --max-wait ran out (default 540s, DALEQ_MAX_WAIT; 0 = no limit).
Home: DALEQ_HOME, else the folder set with daleq home (default: per-OS state dir); socket: DALEQ_SOCKET.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		if len(args) == 0 {
			return 64
		}
		return 0
	}
	if args[0] != "supervise" && wantsHelp(args[1:]) {
		if text, ok := commandHelp(args[0]); ok {
			fmt.Fprint(stdout, text)
			return 0
		}
	}
	if args[0] != "supervise" && args[0] != "serve" {
		// Windows: an older daleq's home in %LOCALAPPDATA% moves out of AppData (see store/home.go). The daemon and
		// supervisors get DALEQ_HOME from whoever started them, so the move happens in a client, before it starts one.
		if from, to, err := store.MigrateLegacyHome(); err != nil {
			fmt.Fprintf(stderr, "daleq: %v (keeping the old home for now)\n", err)
		} else if from != "" {
			fmt.Fprintf(stderr, "daleq: moved daleq's home from %s to %s, out of AppData, where processes started by "+
				"packaged apps such as the Claude desktop app cannot use it\n", from, to)
		}
	}
	root, source := store.RootSource()
	paths := store.Paths{Root: root}
	switch args[0] {
	case "home", "version", "supervise", "hook":
		// home moves or fixes the folder; a hook must not get in the way of the session; a supervisor's job runs on.
	default:
		if why := store.Missing(root, source); why != "" {
			fmt.Fprintf(stderr, "daleq: %s\n", why)
			return 4
		}
	}
	cl, cerr := client.ForHome(paths, true)
	if cerr != nil {
		fmt.Fprintf(stderr, "daleq: %v (using this machine's daemon)\n", cerr)
	}
	var code int
	var err error
	switch args[0] {
	case "serve":
		code, err = serve(paths, args[1:], stderr)
	case "service":
		code, err = serviceCmd(paths, args[1:], stdout)
	case "stop":
		code, err = stopCmd(paths, args[1:], stdout)
	case "home":
		code, err = homeCmd(paths, source, args[1:], stdout)
	case "update":
		code, err = updateCmd(paths, args[1:], stdout, stderr)
	case "supervise":
		if len(args) != 2 {
			return 64
		}
		err = supervisor.Run(paths, args[1], supervisor.DefaultOptions())
	case "submit":
		code, err = submit(cl, args[1:], stdout, stderr)
	case "run":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			err = usageError{"usage: daleq run TASK [flags] [-- ARGS...]   (daleq tasks lists them)"}
			code = 64
			break
		}
		code, err = submit(cl, append([]string{"--wait", "--task", args[1]}, args[2:]...), stdout, stderr)
	case "tasks":
		code, err = tasksCmd(args[1:], stdout)
	case "init":
		code, err = initCmd(args[1:], stdout)
	case "status":
		code, err = status(cl, args[1:], stdout)
	case "list", "ls":
		code, err = list(cl, args[1:], stdout)
	case "wait":
		code, err = waitCmd(cl, args[1:], stdout, stderr)
	case "logs", "log":
		code, err = logs(cl, args[1:], stdout, stderr)
	case "cancel":
		code, err = cancel(cl, args[1:], stdout)
	case "keep":
		code, err = keepCmd(cl, args[1:], stdout)
	case "pools":
		code, err = poolsCmd(cl, args[1:], stdout)
	case "lease":
		code, err = leaseCmd(cl, args[1:], stdout, stderr)
	case "release":
		code, err = releaseCmd(cl, args[1:], stdout)
	case "leases":
		code, err = leasesCmd(cl, args[1:], stdout)
	case "nodes":
		code, err = nodesCmd(cl, args[1:], stdout)
	case "fetch":
		code, err = fetchCmd(cl, args[1:], stdout)
	case "cluster":
		code, err = clusterCmd(paths, args[1:], stdout, stderr)
	case "top":
		code, err = topCmd(cl, args[1:], stdout)
	case "watch":
		code, err = watchCmd(cl, args[1:], stdout, stderr)
	case "node":
		code, err = nodeCmd(paths, args[1:], stderr)
	case "prune":
		var res server.Response
		if res, err = cl.Call(server.Request{Op: server.OpPrune}); err == nil {
			fmt.Fprintf(stdout, voice.Say("pruned %d job(s)\n", "%d JOBS HAVE BEEN PRUNED.\n"), len(res.Pruned))
		}
	case "mcp":
		err = mcp.Serve(cl, os.Stdin, stdout)
	case "hook":
		switch {
		case len(args) > 1 && args[1] == "pretooluse":
			code = hook.Run(os.Stdin, stdout, stderr)
		case len(args) > 1 && args[1] == "stop":
			code = hook.Stop(os.Stdin, stdout, cl)
		default:
			return 64
		}
	case "doctor":
		code, err = doctor(cl, stdout)
	case "ping":
		var res server.Response
		if res, err = cl.Call(server.Request{Op: server.OpPing}); err == nil {
			fmt.Fprintf(stdout, voice.Say("daleq daemon %s at %s\n", "DAEMON %s IS ACTIVE AT %s.\n"),
				server.VersionLine(res.Version, res.Schema, res.Build), paths.Socket())
		}
	case "version", "--version":
		fmt.Fprintf(stdout, "daleq %s\n", server.VersionLine(server.Version, model.SchemaVersion, server.Build()))
	default:
		err = usageError{fmt.Sprintf(voice.Say("unknown command %s", "COMMAND %s IS UNKNOWN."), args[0])}
	}
	if err != nil {
		fmt.Fprintf(stderr, "daleq: %v\n", err)
		var ue usageError
		switch {
		case errors.As(err, &ue):
			return 64
		case errors.Is(err, flag.ErrHelp):
			return 0
		case client.IsUsage(err):
			return 64
		}
		return 4
	}
	return code
}

// --- daemon ---

func launchSupervisor(paths store.Paths, id string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	logf, err := os.OpenFile(filepath.Join(paths.JobDir(id), "supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "supervise", id) // detached below: no console, so no window
	cmd.Env = append(os.Environ(), "DALEQ_HOME="+paths.Root)
	cmd.Stdout, cmd.Stderr = logf, logf
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go cmd.Wait() //nolint:errcheck // reap it, or it would look alive as a zombie
	return cmd.Process.Pid, nil
}

func serve(paths store.Paths, args []string, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	standby := fs.Bool("standby", false, "if another daemon runs for this home, wait and take over when it exits")
	if _, err := parse(fs, args); err != nil {
		return 64, err
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	if err := paths.Ensure(); err != nil {
		return 4, err
	}
	if err := paths.SecureHome(); err != nil {
		fmt.Fprintf(stderr, "daleq: warning: %v; other users of this machine may be able to read job environments\n", err)
	}
	// A daemon that waits may wait for days, and an update replaces the binary meanwhile: what the waiting process
	// has in memory is then the old version, and taking over with it would undo the update.
	exe, _ := os.Executable()
	startedAs, _ := os.Stat(exe)
	release, err := proc.HoldLock(paths.DaemonLock())
	waited := false
	for *standby && errors.Is(err, proc.ErrLocked) {
		waited = true
		select {
		case <-sigs:
			return 0, nil
		case <-time.After(time.Second):
		}
		release, err = proc.HoldLock(paths.DaemonLock())
	}
	if err == nil && waited && binaryReplaced(exe, startedAs) {
		release()
		fmt.Fprintf(stderr, "%s the daleq binary at %s changed while this daemon waited: starting the new one\n",
			time.Now().UTC().Format(time.RFC3339), exe)
		if err := startAgain(exe, os.Args); err != nil {
			return 4, fmt.Errorf("starting the new binary: %w", err)
		}
		return 0, nil
	}
	if err == nil && os.Getenv("DALEQ_HOME") == "" && store.DefaultRoot() != paths.Root {
		// daleq home moved the folder while this daemon waited for the lock: the next one starts there.
		release()
		fmt.Fprintf(stderr, "daleq's folder moved to %s; this daemon of %s exits\n", store.DefaultRoot(), paths.Root)
		return 0, nil
	}
	if errors.Is(err, proc.ErrLocked) {
		return 4, fmt.Errorf(voice.Say("another daleq daemon is running for %s", "ANOTHER DAEMON ALREADY CONTROLS %s."), paths.Root)
	}
	if err != nil {
		return 4, fmt.Errorf("daemon lock: %w", err)
	}
	var cfg server.Config
	if err := store.ReadJSON(paths.Config(), &cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "daleq: %s: %v (using defaults)\n", paths.Config(), err)
	}
	logf := func(format string, args ...any) {
		fmt.Fprintf(stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
	}
	defer release()
	// One process, whatever the role: a coordinator that hands its role on becomes a node, and a node that takes
	// it over becomes the coordinator, without dropping the daemon lock or the jobs it watches.
	for {
		ccfg, cerr := cluster.Load(paths)
		if cerr != nil && !errors.Is(cerr, cluster.ErrNoCluster) {
			return 4, fmt.Errorf("cluster config: %w", cerr)
		}
		var again bool
		var code int
		var err error
		if cerr == nil && ccfg.Role == cluster.Node {
			again, code, err = serveNode(paths, cfg, ccfg, sigs, logf)
		} else {
			again, code, err = serveCoordinator(paths, cfg, ccfg, cerr == nil, release, sigs, logf)
		}
		if !again {
			return code, err
		}
		logf("restarting in the new role")
	}
}

// serveCoordinator runs the queue: the unix socket, and the cluster's HTTPS listener when this home coordinates
// one. It returns again = true when the role moved to another node and this daemon becomes a node of it.
func serveCoordinator(paths store.Paths, cfg server.Config, ccfg cluster.Config, inCluster bool, release func(),
	sigs <-chan os.Signal, logf func(string, ...any)) (bool, int, error) {
	d, err := server.New(paths, cfg, launchSupervisor)
	if err != nil {
		return false, 4, err
	}
	d.Logf = logf
	d.Awake = awake.System
	if inCluster {
		d.NodeID = ccfg.NodeID
		if _, port, err := net.SplitHostPort(ccfg.Listen); err == nil {
			d.ClusterPort = port
		}
		d.ClusterAddr = ccfg.Coordinator
	}
	d.AdoptLock(release)
	if err := paths.PrepareSocket(); err != nil {
		return false, 4, err
	}
	l, err := d.Serve(paths.Socket())
	if err != nil {
		return false, 4, paths.ExplainSocketError(err)
	}
	var hl net.Listener
	if inCluster {
		tlsCfg, err := cluster.ServerTLS(paths)
		if err != nil {
			l.Close()
			return false, 4, fmt.Errorf("cluster certificate: %w", err)
		}
		if hl, err = d.ServeHTTPS(ccfg.Listen, tlsCfg); err != nil {
			l.Close()
			return false, 4, fmt.Errorf("cluster listener %s: %w", ccfg.Listen, err)
		}
		d.Logf("coordinating cluster on %s (advertised as %s)", ccfg.Listen, ccfg.Coordinator)
		if cfg.Discovery != "off" {
			// Nodes find this coordinator again by the cluster's CA when its address changes (cluster/discover.go).
			found := make(chan struct{})
			defer close(found)
			if err := cluster.ServeDiscovery(ccfg.Listen, ccfg.CAFingerprint, ccfg.NodeID, server.Version, found, d.Logf); err != nil {
				d.Logf("discovery: not answering on the local network: %v", err)
			}
		}
	}
	_ = store.WriteFileAtomic(paths.PIDFile(), []byte(strconv.Itoa(os.Getpid())+"\n"))
	d.Start()
	d.Logf("daleq %s serving on %s (cpu budget %d, io slots %d)", server.VersionLine(server.Version, model.SchemaVersion, server.Build()),
		paths.Socket(), d.Config.CPUBudget, d.Config.IOSlots)
	again := false
	select {
	case <-sigs:
		d.Logf("stopping (running jobs keep going under their supervisors)")
	case <-d.Demoted():
		again = true
		to := d.MovedTo()
		d.Logf("the coordinator role is at %s now; this daemon becomes its node %s", to, ccfg.NodeID)
		if err := becomeNode(paths, ccfg, to); err != nil {
			d.Logf("could not become a node: %v", err)
			again = false
		}
	}
	l.Close()
	if hl != nil {
		hl.Close()
	}
	d.Stop()
	os.Remove(paths.Socket())
	os.Remove(paths.PIDFile())
	return again, 0, nil
}

// becomeNode turns a coordinator that handed its role on into a node of the new one: a node certificate signed
// with the CA key it still holds, then the key and its serving certificate go (only the coordinator keeps them).
func becomeNode(paths store.Paths, ccfg cluster.Config, coordinator string) error {
	if err := cluster.IssueNode(paths, ccfg.NodeID); err != nil {
		return err
	}
	for _, f := range []string{"ca.key", "server.pem", "server.key", "tokens.json"} {
		os.Remove(filepath.Join(cluster.Dir(paths), f))
	}
	return cluster.Save(paths, cluster.Config{Role: cluster.Node, NodeID: ccfg.NodeID, Coordinator: coordinator,
		CAFingerprint: ccfg.CAFingerprint})
}

// --- client commands ---

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func defaultMaxWait() int {
	if v, err := strconv.Atoi(os.Getenv("DALEQ_MAX_WAIT")); err == nil {
		return v
	}
	return 540
}

// parse parses flags anywhere among the positional arguments, until a "--": everything after it is positional,
// verbatim (`daleq submit --wait -- dotnet build -warnaserror`).
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			msg := err.Error()
			if hint := flagHint(fs, msg); hint != "" {
				msg += " (did you mean --" + hint + "?)"
			} else if strings.HasPrefix(msg, "flag provided but not defined") && len(pos) > 0 {
				msg += " (if it is the command's, put the command after --: daleq " + fs.Name() + " [flags] -- CMD...)"
			}
			return nil, usageError{msg}
		}
		rest := fs.Args()
		// flag.Parse consumes a "--" terminator itself; it was one if it is the token just before rest.
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(pos, rest...), nil
		}
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// flagAliases are names people and agents try for a flag daleq calls otherwise.
var flagAliases = map[string]string{"name": "label", "title": "label", "dir": "cwd", "workdir": "cwd",
	"max-time": "timeout", "host": "node", "machine": "node"}

// flagHint is the flag meant by an unknown one, when fs has it.
func flagHint(fs *flag.FlagSet, msg string) string {
	name, ok := strings.CutPrefix(msg, "flag provided but not defined: -")
	if !ok {
		return ""
	}
	if to := flagAliases[strings.TrimLeft(name, "-")]; to != "" && fs.Lookup(to) != nil {
		return to
	}
	return ""
}

func submit(cl client.Client, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("submit", flag.ContinueOnError)
	var r model.Request
	var envs, locks, resources multi
	kind := fs.String("kind", "", "") // unset: the project's default, then the daemon's (cpu)
	fs.IntVar(&r.Weight, "weight", 0, "")
	fs.IntVar(&r.Priority, "priority", 0, "")
	fs.StringVar(&r.Key, "key", "", "")
	fs.BoolVar(&r.Force, "force", false, "")
	fs.IntVar(&r.TimeoutSec, "timeout", 0, "")
	idle := fs.Int("idle-timeout", -1, "")
	checkIn := fs.Int("check-in", -1, "")
	fs.StringVar(&r.FailOn, "fail-on", "", "")
	fs.StringVar(&r.ReadyOn, "ready-on", "", "")
	fs.StringVar(&r.ReadyHTTP, "ready-http", "", "")
	fs.StringVar(&r.ReadyTCP, "ready-tcp", "", "")
	fs.StringVar(&r.ReadyCmd, "ready-cmd", "", "")
	fs.StringVar(&r.Cwd, "cwd", "", "")
	fs.StringVar(&r.Label, "label", "", "")
	fs.StringVar(&r.Task, "task", "", "")
	fs.StringVar(&r.Notify, "notify", "", "")
	fs.StringVar(&r.Plugin, "plugin", "", "")
	argsJSON := fs.String("args", "", "")
	fs.StringVar(&r.Session, "session", "", "")
	fs.Var(&envs, "env", "")
	fs.Var(&locks, "lock", "")
	fs.Var(&resources, "resource", "")
	var needs, tags multi
	fs.Var(&needs, "needs", "")
	fs.Var(&tags, "tag", "")
	fs.StringVar(&r.OS, "os", "", "")
	fs.StringVar(&r.Arch, "arch", "", "")
	fs.StringVar(&r.Node, "node", "", "")
	fs.IntVar(&r.MemoryMB, "memory", 0, "")
	fs.BoolVar(&r.Here, "here", false, "")
	fs.BoolVar(&r.IfNodeUp, "if-node-up", false, "")
	keepAwake := fs.Bool("keep-awake", false, "")
	noKeepAwake := fs.Bool("no-keep-awake", false, "")
	fs.StringVar(&r.Shell, "shell", "", "")
	var after, inputs, outputs multi
	fs.Var(&after, "after", "")
	fs.Var(&inputs, "input", "")
	fs.Var(&outputs, "output", "")
	fs.Var((*multi)(&r.ReuseOn), "reuse-on", "")
	wait := fs.Bool("wait", false, "")
	untilReady := fs.Bool("until-ready", false, "")
	maxWait := fs.Int("max-wait", defaultMaxWait(), "")
	asJSON := fs.Bool("json", false, "")
	quiet := fs.Bool("quiet", false, "")
	fs.BoolVar(quiet, "q", false, "")
	quieter := fs.Bool("qq", false, "")
	summary := fs.String("summary", "", "")
	noPipefail := fs.Bool("no-pipefail", false, "")
	var passEnv, okExit multi
	fs.Var(&passEnv, "pass-env", "")
	fs.Var(&okExit, "ok-exit", "")
	pos, err := parse(fs, args)
	if err == nil && *summary != "" {
		if _, rerr := regexp.Compile(*summary); rerr != nil {
			return 64, usageError{fmt.Sprintf("--summary: %v", rerr)} // before submitting, not after
		}
	}
	if err != nil {
		return 64, err
	}
	if *keepAwake && *noKeepAwake {
		return 64, usageError{"--keep-awake and --no-keep-awake contradict each other"}
	}
	if *keepAwake || *noKeepAwake {
		v := *keepAwake
		r.KeepAwake = &v
	}
	if *noPipefail {
		envs = append(envs, "DALEQ_PIPEFAIL=0")
	}
	if len(pos) == 0 && r.Plugin == "" && r.Task == "" {
		return 64, usageError{"usage: daleq submit [flags] -- CMD...   (or --plugin NAME --args JSON)"}
	}
	if *argsJSON != "" {
		if !json.Valid([]byte(*argsJSON)) {
			return 64, usageError{"--args is not valid JSON"}
		}
		r.Args = json.RawMessage(*argsJSON)
	}
	if len(pos) > 0 {
		cmd, pin, qerr := commandFor(pos, r.Shell, r.OS, r.Node)
		if qerr != nil {
			return 64, usageError{qerr.Error()}
		}
		r.Cmd = cmd
		if pin != "" {
			r.Shell = pin
		}
	}
	r.Kind = model.Kind(*kind)
	if *checkIn >= 0 {
		v := *checkIn
		r.CheckInSec = &v
	}
	if *idle >= 0 {
		r.IdleTimeoutSec = idle
	}
	if r.Cwd == "" {
		r.Cwd, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(r.Cwd); err == nil {
		r.Cwd = abs
	}
	for _, e := range envs {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			return 64, usageError{"--env wants K=V, got " + e}
		}
		if r.Env == nil {
			r.Env = map[string]string{}
		}
		r.Env[k] = v
	}
	for _, l := range locks {
		parts := strings.Split(l, ":")
		lk := model.Lock{Name: parts[0]}
		for _, p := range parts[1:] {
			switch p {
			case "shared", "exclusive":
				lk.Mode = model.LockMode(p)
			case "cluster", "node":
				lk.Scope = p
			default:
				return 64, usageError{"--lock wants NAME[:shared][:cluster], got " + l}
			}
		}
		r.Locks = append(r.Locks, lk)
	}
	r.Needs, r.Tags = needs, tags
	r.After, r.Outputs = after, outputs
	for _, in := range inputs {
		parts := strings.SplitN(in, ":", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return 64, usageError{"--input wants JOB:OUTPUT[:DIR], got " + in}
		}
		inp := model.Input{Job: parts[0], Name: parts[1]}
		if len(parts) == 3 {
			inp.As = parts[2]
		}
		r.Inputs = append(r.Inputs, inp)
	}
	for _, rs := range resources {
		name, n, perr := project.ParseResource(rs)
		if perr != nil {
			return 64, usageError{"--resource wants POOL or POOL:N, got " + rs}
		}
		if r.Resources == nil {
			r.Resources = map[string]int{}
		}
		r.Resources[name] += n
	}
	for _, c := range okExit {
		for _, part := range strings.Split(c, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || n <= 0 || n > 255 {
				return 64, usageError{"--ok-exit wants exit codes 1-255, got " + c}
			}
			r.OkExit = append(r.OkExit, n)
		}
	}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if _, set := r.Env[k]; !set && passes(passEnv, k) {
			if r.Env == nil {
				r.Env = map[string]string{}
			}
			r.Env[k] = v
		}
	}
	applied, err := project.Apply(&r)
	if err != nil {
		return 64, usageError{err.Error()} // don't run without the environment the project asked for
	}
	r.ShellFamily = shellFamily(r)
	if applied.Task != "" && !*quieter {
		fmt.Fprintf(stderr, "daleq: task %s: %s\n", applied.Task, r.Cmd)
		if r.ReadyCmd != "" { // a command of the project's too: show it like the task's own
			fmt.Fprintf(stderr, "daleq: task %s: ready_cmd: %s\n", applied.Task, r.ReadyCmd)
		}
	}
	if len(applied.Env) > 0 && !*quieter {
		note := "daleq: project env: " + strings.Join(applied.Env, ", ")
		if len(applied.Overrides) > 0 {
			note += " (replaces the inherited " + strings.Join(applied.Overrides, ", ") + ")"
		}
		if applied.Pinned && cl.Cluster {
			note += " (runs on this machine: the values are local paths)"
		}
		fmt.Fprintln(stderr, note)
	}
	if len(applied.Needs) > 0 && !*quieter {
		fmt.Fprintln(stderr, "daleq: project requires: "+strings.Join(applied.Needs, ", "))
	}
	for _, in := range r.Inputs {
		if *quieter {
			break
		}
		where := "into its checkout on whichever machine runs it"
		if r.Here || !cl.Cluster {
			where = "into " + filepath.Join(r.Cwd, filepath.FromSlash(in.As)) + " (your work tree: give the input a DIR to keep it apart)"
		} else {
			where = "into " + filepath.Join(r.Cwd, filepath.FromSlash(in.As)) + " if it runs on this machine, else " + where
		}
		fmt.Fprintf(stderr, "daleq: input %s:%s unpacks %s\n", in.Job, in.Name, where)
	}
	if len(applied.ReuseOn) > 0 && !*quieter {
		fmt.Fprintf(stderr, "daleq: task %s: its result is reused while the files matching %s are unchanged "+
			"(reuse_on); other edits do not run it again\n", applied.Task, strings.Join(applied.ReuseOn, ", "))
	}
	if len(applied.Ignored) > 0 {
		fmt.Fprintln(stderr, "daleq: warning: skipped keys this daleq does not know (a newer daleq, or a typo): "+
			strings.Join(applied.Ignored, ", "))
	}
	if r.Session == "" {
		r.Session = client.SessionID()
	}
	if cl.Remote == nil {
		noteUnforwarded(cl, r.Env, stderr)
	}
	res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &r})
	if err != nil {
		return 4, err
	}
	v := *res.Job
	if v.ToolsChanged != "" && !v.Attached {
		fmt.Fprintf(stderr, "daleq: running again: tools changed since the last success (%s)\n", v.ToolsChanged)
	}
	if len(r.ReuseOn) > 0 && v.Request.ReuseFallback != "" {
		fmt.Fprintf(stderr, "daleq: warning: %s\n", v.Request.ReuseFallback)
	}
	if v.State == model.Queued && strings.Contains(v.Waiting, "is not reporting") {
		// Said at once: with --wait nothing else would be heard until the wait runs out.
		fmt.Fprintf(stderr, "daleq: warning: %s waits for a node that is not there: %s (--if-node-up fails such a job at once; daleq cancel %s takes it back)\n", v.ID, v.Waiting, v.ID)
	}
	if !*wait && !*untilReady {
		if *asJSON {
			return 0, printJSON(stdout, v)
		}
		fmt.Fprintln(stdout, v.ID)
		if n := reusedNote(v); n != "" {
			fmt.Fprintf(stderr, "daleq: %s %s\n", v.ID, n)
		} else if v.Attached {
			fmt.Fprintf(stderr, "daleq: %s %s (attached: the same command is already %s)\n", v.ID, describeState(v), v.State)
		} else {
			fmt.Fprintf(stderr, "daleq: %s %s\n", v.ID, describeState(v))
		}
		if v.State.Active() {
			fmt.Fprintf(stderr, "daleq: to wait for it: daleq wait %s (not a loop over daleq status)\n", v.ID)
		}
		if v.SourceChanged {
			fmt.Fprintf(stderr, "daleq: %s\n", staleAttachNote(v.ID))
		}
		return 0, nil
	}
	if n := reusedNote(v); n != "" && !*asJSON {
		fmt.Fprintf(stdout, "%s %s\n", v.ID, n) // stdout: a reused result must never pass for a fresh one
	} else if v.Attached {
		fmt.Fprintf(stderr, "daleq: attached to %s (%s)\n", v.ID, v.State)
	}
	if v.SourceChanged {
		fmt.Fprintf(stderr, "daleq: %s\n", staleAttachNote(v.ID))
	}
	return finishWait(cl, v.ID, time.Duration(*maxWait)*time.Second, *untilReady, *asJSON, quietLevel(*quiet, *quieter), *summary, stdout, stderr)
}

// staleAttachNote warns that submit joined a run that started before the caller's latest changes.
func staleAttachNote(id string) string {
	return "attached to a run started before your changes, so it does not test them; daleq cancel " + id + " and submit again to test them"
}

// passes reports whether --pass-env patterns (NAME, or PREFIX*) name the variable k.
func passes(patterns []string, k string) bool {
	for _, p := range patterns {
		if p == k || (strings.HasSuffix(p, "*") && strings.HasPrefix(k, strings.TrimSuffix(p, "*"))) {
			return true
		}
	}
	return false
}

// shellOnly are variables of an interactive or agent shell that no job is expected to need.
var shellOnly = regexp.MustCompile(`^(_|PWD|OLDPWD|SHLVL|PS[1-4]|TERM|COLUMNS|LINES|SHELL|LOGNAME|USER|HOME|TMPDIR|MAIL|` +
	`LANG|LC_\w+|(TERM|ITERM|VSCODE|SSH|XPC|TMUX|STY|CLAUDE|CLAUDECODE|ANTHROPIC|OTEL|DALEQ|Apple|COLORTERM|WINDOWID|` +
	`DISPLAY|SECURITYSESSIONID|COMMAND_MODE|LaunchInstanceID|MallocNanoZone|CODEX|CURSOR|ENABLE|NODE_OPTIONS|BASH_FUNC|` +
	`OLDPWD|GIT_EDITOR|EDITOR|PAGER|__\w*|_\w*)\w*)$`)

// unforwarded are the names of the submitter's variables (KEY=VALUE) that a job will not get: not in the
// daemon's environment, not passed with --env, and not shell plumbing. Sorted.
// On Windows, variable names are case-insensitive: Git Bash spells them SYSTEMROOT, a daemon started elsewhere
// SystemRoot, and both are the same variable.
func unforwarded(mine, daemonNames []string, env map[string]string) []string {
	key := func(k string) string { return k }
	if envNamesFold {
		key = strings.ToUpper
	}
	daemon := map[string]bool{}
	for _, k := range daemonNames {
		daemon[key(k)] = true
	}
	for k := range env {
		daemon[key(k)] = true // passed with --env
	}
	var missing []string
	for _, kv := range mine {
		k, _, _ := strings.Cut(kv, "=")
		if k == "" || daemon[key(k)] || shellOnly.MatchString(k) || (envNamesFold && windowsShellOnly.MatchString(k)) {
			continue // "" is Windows' per-drive "=C:=C:\src", which no job inherits by name
		}
		missing = append(missing, k)
	}
	sort.Strings(missing)
	return missing
}

// envNamesFold is whether environment variable names ignore case (Windows).
var envNamesFold = runtime.GOOS == "windows"

// windowsShellOnly are variables Git Bash (MSYS2) adds for itself on Windows.
var windowsShellOnly = regexp.MustCompile(`(?i)^(MSYSTEM\w*|EXEPATH|PLINK_PROTOCOL|MINGW_\w+|ORIGINAL_\w+|ACLOCAL_PATH|` +
	`MANPATH|INFOPATH|PKG_CONFIG_\w+|CONFIG_SITE|HOSTNAME|SHELL|TERM)$`)

// noteUnforwarded tells the submitter which of its exported variables the job will not see: jobs inherit the
// daemon's environment, not the submitting shell's, so `export X=1 && daleq submit -- script` runs without X.
// Names only, never values; shell and agent plumbing is left out.
func noteUnforwarded(cl client.Client, env map[string]string, stderr io.Writer) {
	res, err := cl.Call(server.Request{Op: server.OpPing, All: true})
	if err != nil || res.EnvNames == nil {
		return // an older daemon: nothing to compare with
	}
	missing := unforwarded(os.Environ(), res.EnvNames, env)
	if len(missing) == 0 {
		return
	}
	if len(missing) > 8 {
		missing = append(missing[:8], fmt.Sprintf("… %d more", len(missing)-8))
	}
	fmt.Fprintf(stderr, "daleq: note: the job does not get %s from this shell (jobs inherit the daemon's environment): --env K=V or --pass-env NAME\n",
		strings.Join(missing, ", "))
}

// reusedNote says that submit returned an earlier finished run instead of running the command, or "".
func reusedNote(v model.View) string {
	if !v.Attached || v.FinishedAt == nil {
		return ""
	}
	on := "on the same tree"
	if g := v.Request.ReuseOn; len(g) > 0 && v.Request.ReuseFallback == "" {
		// The key covered less than the tree: name it, so a glob that misses a file the result depends on shows.
		on = "with the same files matching " + strings.Join(g, ", ") + " (reuse_on: no other file was compared)"
	}
	return fmt.Sprintf("REUSED: an earlier run of the same command %s, %s %s ago; --force runs it again",
		on, v.State, time.Since(*v.FinishedAt).Round(time.Second))
}

// summaryLine matches the result lines of common test runners, for -qq: go test's ok lines, pytest's
// "== 3 passed in 0.1s ==", VSTest's "Passed! - Failed: 0, Passed: 12…", MTP's "Test run summary:" and its
// total/failed/succeeded/skipped lines, cargo's "test result:", jest's "Tests: 5 passed", vitest's "Tests 5 passed",
// gtest's "[  PASSED  ] 5 tests", ctest's "100% tests passed", mocha's "5 passing (12ms)" and rspec's "5 examples".
const summaryLine = `^(ok\s+\S+\s|=+ .*(\d+ (passed|failed)|no tests ran).* =+$|\s*(Passed|Failed|Skipped)!\s+-|\s*Test run summary:|\s+(total|failed|succeeded|skipped): \d+$|test result: |\s*Tests:?\s+\d+ |\[  PASSED  \] \d+ test|\d+% tests passed|\s+\d+ passing \(|\d+ examples?, \d+ failures?)`

// summaryLines returns the last run of adjacent output lines matching re (MTP prints its summary over five lines),
// at most 6: the end of the run, which a long go test ./... ends with.
func summaryLines(cl client.Client, v model.View, re string) []string {
	const window = 8 << 20 // the summary is at the end; don't scan a huge log from the start
	offset := max(v.LogSize-window, 0)
	var run []string
	var runEnd int64 = -1
	goRan, goNone := 0, 0 // in the run: go test's "ok" lines for packages whose tests ran, and where -run matched none
	grep := re
	if re == summaryLine {
		grep = re + "|" + goNoTests // go test's "?" lines join its "ok" lines into one run, and are not shown
	}
	for {
		res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: v.ID, Offset: offset, MaxBytes: 1 << 20, Grep: grep})
		if err != nil || res.Grep == nil {
			return run
		}
		for _, entry := range strings.Split(strings.TrimSuffix(res.Grep.Text, "\n"), "\n") {
			at, line, ok := strings.Cut(entry, ": ")
			n, err := strconv.ParseInt(at, 10, 64)
			if !ok || err != nil {
				continue
			}
			if n != runEnd && n != runEnd+1 { // +1: the grep drops a CRLF line's \r
				run = run[:0]
				goRan, goNone = 0, 0
			}
			runEnd = n + int64(len(line)) + 1
			if goNoTestsRE.MatchString(line) {
				continue
			}
			run = append(run, strings.TrimRight(line, " \t"))
			if goOK.MatchString(line) {
				if strings.Contains(line, "[no tests to run]") {
					goNone++
				} else {
					goRan++
				}
			}
		}
		if !res.Grep.More || res.Grep.NextOffset <= offset {
			break
		}
		offset = res.Grep.NextOffset
	}
	// A go test ./... ends with one ok line per package (separated by "?" lines for packages without tests), so its
	// last lines say little: the last package may have had nothing matching -run while others ran. Count them.
	if goRan+goNone > 1 && allMatch(run, goOK) {
		line := fmt.Sprintf("go test: tests ran in %d package(s)", goRan)
		if goNone > 0 {
			line += fmt.Sprintf(", %d had no tests to run", goNone)
		}
		return []string{line}
	}
	if len(run) > 6 {
		run = run[len(run)-6:]
	}
	return run
}

var goOK = regexp.MustCompile(`^ok\s+\S+\s`)

// goNoTests is go test's line for a package without test files.
const goNoTests = `^\?\s+\S+\s+\[no test files\]`

var goNoTestsRE = regexp.MustCompile(goNoTests)

func allMatch(lines []string, re *regexp.Regexp) bool {
	for _, l := range lines {
		if !re.MatchString(l) {
			return false
		}
	}
	return len(lines) > 0
}

// quietLevel is 0 (full output), 1 (-q: state line and last lines) or 2 (-qq: the last lines only on failure).
func quietLevel(q, qq bool) int {
	switch {
	case qq:
		return 2
	case q:
		return 1
	}
	return 0
}

// finishWait waits for a job and prints it: in full, as JSON, or quiet (see quietLevel).
func finishWait(cl client.Client, ref string, maxWait time.Duration, untilReady, asJSON bool, quiet int, summary string, stdout, stderr io.Writer) (int, error) {
	if summary != "" {
		if _, err := regexp.Compile(summary); err != nil {
			return 64, usageError{fmt.Sprintf("--summary: %v", err)}
		}
	}
	last := ""
	v, err := cl.WaitFor(ref, maxWait, untilReady, func(v model.View) {
		if s := describeState(v); s != last && quiet == 0 {
			fmt.Fprintf(stderr, "daleq: %s %s\n", v.ID, s)
			last = s
		}
	})
	if err != nil {
		return 4, err
	}
	if asJSON {
		if err := printJSON(stdout, v); err != nil {
			return 4, err
		}
	} else if quiet > 0 {
		fmt.Fprintf(stdout, "%s  %s\n", v.ID, describeState(v))
		ok := v.State == model.Succeeded || (untilReady && v.State == model.Ready)
		shown := ""
		switch {
		case quiet == 1 || !ok:
			if v.Tail != "" {
				fmt.Fprintln(stdout, v.Tail)
				shown = v.Tail
			}
		case v.State == model.Succeeded:
			if l := mcp.FailureLine.FindString(v.Tail); l != "" { // -qq hides the tail, so never a hidden failure
				fmt.Fprintf(stdout, "warning: exit 0, but the output has a %q line (daleq logs %s --tail 30)\n", strings.TrimSpace(l), v.ID)
			}
		}
		// The summary says what a bare "succeeded" can't (12 tests passed, or none ran); with -q, unless the tail has it.
		if v.State.Terminal() && (summary != "" || quiet == 2) {
			re := summary
			if re == "" {
				re = summaryLine
			}
			for _, l := range summaryLines(cl, v, re) {
				if !strings.Contains(shown, l) {
					fmt.Fprintln(stdout, l)
				}
			}
		}
	} else {
		printView(stdout, v, true)
	}
	if untilReady && v.State == model.Ready {
		return 0, nil
	}
	if v.Request.Plugin != "" && v.State.Terminal() && v.ExitCode != nil {
		return *v.ExitCode, nil // plugins have finer codes (e.g. 2 = build failed)
	}
	if !v.State.Terminal() {
		fmt.Fprintf(stderr, "daleq: stopped waiting after %s; %s keeps running — daleq wait %s\n", maxWait, v.ID, v.ID)
	}
	return v.State.ExitCode(), nil
}

func waitCmd(cl client.Client, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	maxWait := fs.Int("max-wait", defaultMaxWait(), "")
	untilReady := fs.Bool("until-ready", false, "")
	asJSON := fs.Bool("json", false, "")
	quiet := fs.Bool("quiet", false, "")
	fs.BoolVar(quiet, "q", false, "")
	quieter := fs.Bool("qq", false, "")
	summary := fs.String("summary", "", "")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		return 64, usageError{"usage: daleq wait REF [--max-wait SEC] [--until-ready] [--json | -q | -qq] [--summary RE]"}
	}
	return finishWait(cl, pos[0], time.Duration(*maxWait)*time.Second, *untilReady, *asJSON, quietLevel(*quiet, *quieter), *summary, stdout, stderr)
}

func status(cl client.Client, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	onlyState := fs.Bool("state", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return 64, err
	}
	if len(pos) == 0 {
		if *onlyState {
			return 64, usageError{"usage: daleq status REF --state"}
		}
		return list(cl, args, stdout)
	}
	res, err := cl.Call(server.Request{Op: server.OpStatus, Ref: pos[0]})
	if err != nil {
		return 4, err
	}
	if *onlyState {
		// For scripts: the state and nothing of the job's output, in which a grep finds "running" or "failed" too.
		fmt.Fprintln(stdout, res.Job.State)
		return res.Job.State.ExitCode(), nil
	}
	if *asJSON {
		return 0, printJSON(stdout, *res.Job)
	}
	printView(stdout, *res.Job, true)
	return 0, nil
}

func list(cl client.Client, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	all := fs.Bool("all", false, "")
	limit := fs.Int("limit", 10, "")
	asJSON := fs.Bool("json", false, "")
	label := fs.String("label", "", "")
	if _, err := parse(fs, args); err != nil {
		return 64, err
	}
	req := server.Request{Op: server.OpList, All: *all, Limit: *limit}
	if *label != "" {
		req.All = true // filter everything, then apply the limit
	}
	res, err := cl.Call(req)
	if err != nil {
		return 4, err
	}
	left := res.Total - len(res.Jobs) // finished jobs older than the ones listed
	if *label != "" {
		want := strings.ToLower(*label)
		var kept []model.View
		left = 0
		for _, v := range res.Jobs {
			if !strings.Contains(strings.ToLower(v.Request.Label), want) {
				continue
			}
			if *all || len(kept) < *limit || v.State.Active() {
				kept = append(kept, v)
			} else {
				left++
			}
		}
		res.Jobs = kept
	}
	if *asJSON {
		return 0, printJSON(stdout, res.Jobs)
	}
	if len(res.Jobs) == 0 {
		fmt.Fprintln(stdout, "no jobs")
	}
	for _, v := range res.Jobs {
		what := short(v.Request.Cmd, 60)
		if v.Request.Label != "" {
			what = "[" + v.Request.Label + "] " + short(v.Request.Cmd, 40)
		}
		fmt.Fprintf(stdout, "%s  %-30s  %s\n", v.ID, describeState(v), what)
	}
	if left > 0 && !*all {
		// Said aloud: a job that is not listed is not a job that is gone, and a grep of this list cannot tell.
		jobs := "jobs"
		if left == 1 {
			jobs = "job"
		}
		fmt.Fprintf(stdout, "(%d older finished %s not shown: daleq list --all, or daleq status ID for one job)\n", left, jobs)
	}
	return 0, nil
}

func logs(cl client.Client, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	tail := fs.Int("tail", 0, "")
	offset := fs.Int64("offset", 0, "")
	follow := fs.Bool("follow", false, "")
	fs.BoolVar(follow, "f", false, "")
	maxWait := fs.Int("max-wait", defaultMaxWait(), "")
	grep := fs.String("grep", "", "")
	since, until := fs.String("since", "", ""), fs.String("until", "", "")
	before, after, around := fs.Int("B", 0, ""), fs.Int("A", 0, ""), fs.Int("C", 0, "")
	fs.IntVar(around, "context", 0, "")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 || (*grep != "" && (*tail > 0 || *follow)) || (*grep == "" && *before+*after+*around != 0) {
		return 64, usageError{"usage: daleq logs REF [--tail N | --offset N | --grep RE [-C N | -B N | -A N] [--offset N]] " +
			"[--since WHEN] [--until WHEN] [--follow [--max-wait SEC]]"}
	}
	ref := pos[0]
	if *before == 0 {
		*before = *around
	}
	if *after == 0 {
		*after = *around
	}
	// window checks that the daemon read --since/--until, and keeps them where its first answer put them: "2m" must
	// not move while the output is read piece by piece.
	window := func(w *server.LogWindow) error {
		if *since == "" && *until == "" {
			return nil
		}
		if w == nil {
			return fmt.Errorf("the daemon is older than --since/--until: restart it (daleq doctor says how)")
		}
		*since, *until = w.Since, w.Until
		return nil
	}
	if *grep != "" {
		for {
			res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: ref, Offset: *offset, MaxBytes: 1 << 20, Grep: *grep,
				Since: *since, Until: *until, CtxBefore: *before, CtxAfter: *after})
			if err != nil {
				return 4, err
			}
			if res.Grep == nil {
				return 4, fmt.Errorf("the daemon is older than --grep: restart it (daleq doctor says how)")
			}
			if *before+*after > 0 && res.Grep.Before+res.Grep.After == 0 {
				return 4, fmt.Errorf("the daemon is older than -A/-B/-C: restart it (daleq doctor says how)")
			}
			if err := window(res.Grep.Window); err != nil {
				return 4, err
			}
			io.WriteString(stdout, res.Grep.Text)
			if !res.Grep.More {
				if res.Grep.Matches == 0 {
					return 1, nil // like grep: nothing matched
				}
				return 0, nil
			}
			*offset = res.Grep.NextOffset
		}
	}
	if *tail > 0 {
		res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: ref, TailLines: *tail, Since: *since, Until: *until})
		if err != nil {
			return 4, err
		}
		if err := window(res.Logs.Window); err != nil {
			return 4, err
		}
		fmt.Fprintln(stdout, res.Logs.Text)
		if !*follow {
			return 0, nil
		}
		*offset = res.Logs.NextOffset
	}
	var deadline time.Time
	if *maxWait > 0 {
		deadline = time.Now().Add(time.Duration(*maxWait) * time.Second)
	}
	for {
		res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: ref, Offset: *offset, MaxBytes: 1 << 20, Since: *since, Until: *until})
		if err != nil {
			return 4, err
		}
		c := res.Logs
		if err := window(c.Window); err != nil {
			return 4, err
		}
		io.WriteString(stdout, c.Text)
		*offset = c.NextOffset
		if c.EOF || (!*follow && c.NextOffset >= c.Size) {
			return 0, nil
		}
		if c.NextOffset < c.Size {
			continue
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			fmt.Fprintf(stderr, "daleq: stopped following at offset %d; still %s — daleq logs %s --offset %d --follow\n", *offset, c.State, ref, *offset)
			return model.StillRunning, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func keepCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 64, usageError{"usage: daleq keep REF"}
	}
	res, err := cl.Call(server.Request{Op: server.OpKeep, Ref: args[0]})
	if err != nil {
		return 4, err
	}
	v := *res.Job
	next := "it is never asked about"
	if v.Request.CheckInSec != nil && *v.Request.CheckInSec > 0 && v.CheckIn != nil && v.CheckIn.KeptAt != nil {
		next = "asked again at " + v.CheckIn.KeptAt.Add(time.Duration(*v.Request.CheckInSec)*time.Second).Local().Format("15:04")
	}
	fmt.Fprintf(stdout, "%s kept (%s); %s\n", v.ID, describeState(v), next)
	return 0, nil
}

// cancelWait bounds how long cancel waits for a job's processes to exit: the supervisor's SIGTERM grace (5 s) and
// then some.
const cancelWait = 15 * time.Second

func cancel(cl client.Client, args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 64, usageError{"usage: daleq cancel REF"}
	}
	res, err := cl.Call(server.Request{Op: server.OpCancel, Ref: args[0]})
	if err != nil {
		return 4, err
	}
	v := *res.Job
	if !v.State.Terminal() { // a running job: return once its process tree is gone, not when the signal is sent
		if w, err := cl.WaitFor(v.ID, cancelWait, false, nil); err == nil {
			v = w
		}
	}
	if !v.State.Terminal() {
		fmt.Fprintf(stdout, "%s stop signal sent; still stopping after %s (daleq status %s)\n", v.ID, cancelWait, v.ID)
		return model.StillRunning, nil
	}
	fmt.Fprintf(stdout, "%s %s\n", v.ID, describeState(v))
	return 0, nil
}

// --- output ---

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false) // commands and output are full of &&, < and >
	return enc.Encode(v)
}

func short(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n-1] + "…"
	}
	return s
}

func dur(sec float64) string {
	d := time.Duration(sec * float64(time.Second)).Round(time.Second)
	return d.String()
}

func describeState(v model.View) string {
	switch v.State {
	case model.Queued:
		s := "queued"
		if v.Position != nil {
			s = fmt.Sprintf("queued (position %d)", *v.Position+1)
		}
		if v.Waiting != "" {
			s += ": " + v.Waiting
		}
		return s
	case model.Running, model.Ready:
		s := string(v.State)
		switch {
		case v.Phase != "" && v.Progress != nil:
			s += " (" + v.Phase + ", " + v.Progress.String() + ")"
		case v.Phase != "":
			s += " (" + v.Phase + ")"
		case v.Progress != nil:
			s += " (" + v.Progress.String() + ")"
		}
		if v.DurationSec != nil {
			s += " " + dur(*v.DurationSec)
		}
		if v.LastOutputAt != nil {
			if quiet := time.Since(*v.LastOutputAt); quiet >= time.Minute {
				s += fmt.Sprintf(", no output for %s", quiet.Round(time.Second))
			}
		}
		if v.CancelRequested {
			s += ", cancelling"
		} else if v.CheckIn != nil && v.CheckIn.AskedAt != nil {
			s += ", " + model.CheckInNote(v.Job)
		}
		return s
	}
	s := string(v.State)
	if v.ExitCode != nil {
		s += fmt.Sprintf(" (exit %d)", *v.ExitCode)
	}
	if v.DurationSec != nil {
		s += " in " + dur(*v.DurationSec)
	}
	// Why, where the state and the exit code do not say it: a job whose command exited 0 fails when an output it
	// declared is missing, and "failed (exit 0)" alone reads as a contradiction.
	if v.KillReason != "" && (v.State == model.Failed || v.State == model.Orphaned) {
		s += ": " + short(v.KillReason, 120)
	}
	return s
}

func printView(w io.Writer, v model.View, withTail bool) {
	fmt.Fprintf(w, "%s  %s\n", v.ID, describeState(v))
	fmt.Fprintf(w, "  cmd: %s\n  cwd: %s\n", short(v.Request.Cmd, 200), v.Request.Cwd)
	if v.Key != "" {
		fmt.Fprintf(w, "  key: %s\n", v.Key)
	}
	ts := func(name string, t *time.Time) {
		if t != nil {
			fmt.Fprintf(w, "  %s: %s\n", name, t.UTC().Format(time.RFC3339))
		}
	}
	ts("submitted", &v.SubmittedAt)
	ts("started", v.StartedAt)
	ts("ready", v.ReadyAt)
	if v.ReadyAt != nil && v.ReadyBy != "" {
		fmt.Fprintf(w, "  ready by: %s\n", model.ReadyNote(v.ReadyBy))
	}
	ts("finished", v.FinishedAt)
	if v.KillReason != "" {
		fmt.Fprintf(w, "  reason: %s\n", v.KillReason)
	}
	for _, sl := range v.Slots {
		fmt.Fprintf(w, "  slot: %s\n", sl)
	}
	if len(v.Result) > 0 {
		var r struct {
			Status   string `json:"status"`
			Summary  string `json:"summary"`
			Failures []struct {
				ID      string `json:"id"`
				Message string `json:"message"`
			} `json:"failures"`
			Errors []string `json:"errors"`
		}
		if json.Unmarshal(v.Result, &r) == nil {
			fmt.Fprintf(w, "  result: %s — %s\n", r.Status, r.Summary)
			for i, f := range r.Failures {
				if i == 20 {
					fmt.Fprintf(w, "    … %d more\n", len(r.Failures)-20)
					break
				}
				fmt.Fprintf(w, "    ✗ %s: %s\n", f.ID, short(f.Message, 200))
			}
			for i, e := range r.Errors {
				if i == 10 {
					break
				}
				fmt.Fprintf(w, "    %s\n", short(e, 200))
			}
		}
	}
	if v.PeakMemoryMB > 0 {
		fmt.Fprintf(w, "  memory: %d MB at most\n", v.PeakMemoryMB)
	}
	if v.LogDropped > 0 {
		fmt.Fprintf(w, "  output: %d bytes, %d dropped from the middle by the log cap (daleq logs %s)\n", v.LogSize, v.LogDropped, v.ID)
	} else {
		fmt.Fprintf(w, "  output: %d bytes (daleq logs %s)\n", v.LogSize, v.ID)
	}
	if withTail && v.Tail != "" {
		fmt.Fprintln(w, "  --- last lines ---")
		for _, l := range strings.Split(v.Tail, "\n") {
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
}

// serveNode runs a machine that joined a cluster: its node syncs with the coordinator over HTTPS and runs the jobs
// it is given; the local socket only answers pings (clients here talk to the coordinator directly). It follows the
// coordinator when it moves, looks for it among the peers when it goes quiet, and returns again = true when this
// node takes the coordinator role over.
func serveNode(paths store.Paths, cfg server.Config, ccfg cluster.Config, sigs <-chan os.Signal, logf func(string, ...any)) (bool, int, error) {
	cfg = cfg.WithDefaults()
	tlsCfg, err := cluster.ClientTLS(paths)
	if err != nil {
		return false, 4, fmt.Errorf("cluster certificate: %w", err)
	}
	if err := paths.PrepareSocket(); err != nil {
		return false, 4, err
	}
	l, err := server.ServeNodeSocket(paths.Socket(), ccfg.Coordinator)
	if err != nil {
		return false, 4, paths.ExplainSocketError(err)
	}
	remote := client.NewRemote(ccfg.Coordinator, tlsCfg)
	coord := client.Coordinator{Client: client.Client{Paths: paths, Remote: remote}}
	host, _ := os.Hostname()
	agent := &server.NodeAgent{Paths: paths, Launch: launchSupervisor, Logf: logf,
		Info: server.NodeInfo{ID: ccfg.NodeID, Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH,
			CPUBudget: cfg.CPUBudget, IOSlots: cfg.IOSlots, Version: server.Version, Home: paths.HomeID(), Tags: cfg.Tags},
		Detect: true, PluginConfig: cfg.Plugins, ReportPools: true, Builds: cfg.BuildLimits(),
		Coord: coord, Every: time.Duration(cfg.PollMillis) * time.Millisecond, Promoted: make(chan struct{}),
		Awake: awake.System, AwakeMode: cfg.KeepAwake, AwakeMaxHours: cfg.KeepAwakeMaxHours}
	if agent.AwakeMaxHours <= 0 {
		agent.AwakeMaxHours = 12
	}
	follow := func(addr string) {
		remote.SetAddr(addr)
		ccfg.Coordinator = addr
		if err := cluster.Save(paths, ccfg); err != nil {
			logf("save cluster.json: %v", err)
		}
	}
	// Updates the user agreed to on the coordinator (daleq cluster update).
	upd := &nodeUpdater{paths: paths, off: cfg.Updates == "off", logf: logf}
	agent.Update, agent.UpdateReport = upd.order, upd.report
	agent.OnRedirect = follow
	agent.OnPeers = func(addrs []string) { _ = cluster.SavePeers(paths, addrs) }
	agent.OnState = func(sha string) {
		rc, err := coord.Blob(sha)
		if err != nil {
			return
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err == nil {
			_ = store.WriteFileAtomic(cluster.StateFile(paths), data)
		}
	}
	var lastSearch time.Time
	askedInVain := false
	agent.OnSyncFailing = func(since time.Duration) {
		if since < 2*time.Duration(cfg.LeaseSec)*time.Second || time.Since(lastSearch) < 30*time.Second {
			return
		}
		lastSearch = time.Now()
		// The address this node joined with first: a peer name (a .local hostname, another node's address) may
		// reach the same coordinator for now, but resolve badly later.
		candidates := cluster.LoadPeers(paths)
		if ccfg.Joined != "" {
			candidates = append([]string{ccfg.Joined}, candidates...)
		}
		for _, peer := range candidates {
			if peer == remote.Addr() {
				continue
			}
			probe := client.Client{Paths: paths, Remote: client.NewRemote(peer, tlsCfg)}
			if _, err := probe.Call(server.Request{Op: server.OpPing}); err == nil {
				logf("node %s: the coordinator answers at %s now", ccfg.NodeID, peer)
				follow(peer)
				agent.Retarget()
				return
			}
		}
		// No address it knows answers: the coordinator's machine may have another one now. Ask the local network
		// who coordinates this cluster. Whoever answers must still prove itself with the cluster's certificate.
		if cfg.Discovery == "off" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		found := cluster.Discover(ctx, ccfg.CAFingerprint, cluster.Port(remote.Addr()), 2*time.Second)
		cancel()
		if len(found) == 0 && !askedInVain {
			askedInVain = true // once per daemon: this repeats every 30 s while the coordinator is away
			logf("node %s: no address it knows reaches the coordinator, and nobody on the local network answered for this cluster", ccfg.NodeID)
		}
		for _, addr := range found {
			probe := client.Client{Paths: paths, Remote: client.NewRemote(addr, tlsCfg)}
			if _, err := probe.Call(server.Request{Op: server.OpPing}); err != nil {
				logf("node %s: %s says it coordinates this cluster but did not prove it: %v", ccfg.NodeID, addr, err)
				continue
			}
			logf("node %s: found the coordinator on the local network at %s (it was at %s)", ccfg.NodeID, addr, remote.Addr())
			follow(addr)
			agent.Retarget()
			return
		}
	}
	agent.OnPromote = func(p server.Promote) error {
		rc, err := coord.Blob(p.Blob)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(paths.Root, ".state-*")
		if err != nil {
			rc.Close()
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = io.Copy(tmp, rc)
		rc.Close()
		if err != nil {
			tmp.Close()
			return err
		}
		if _, err := tmp.Seek(0, 0); err != nil {
			tmp.Close()
			return err
		}
		err = server.TakeOver(paths, tmp)
		tmp.Close()
		if err != nil {
			return err
		}
		return becomeCoordinator(paths, ccfg, p.Advertise)
	}
	_ = store.WriteFileAtomic(paths.PIDFile(), []byte(strconv.Itoa(os.Getpid())+"\n"))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { agent.Run(stop); agent.ReleaseAwake(); close(done) }()
	logf("daleq %s: node %s of the cluster at %s (cpu budget %d, io slots %d)", server.Version, ccfg.NodeID, ccfg.Coordinator, cfg.CPUBudget, cfg.IOSlots)
	again := false
	select {
	case <-sigs:
		logf("stopping (running jobs keep going under their supervisors)")
	case <-agent.Promoted:
		again = true
		logf("node %s is the coordinator now", ccfg.NodeID)
	}
	close(stop)
	<-done
	l.Close()
	os.Remove(paths.Socket())
	os.Remove(paths.PIDFile())
	return again, 0, nil
}

// becomeCoordinator makes this home the coordinator after it took the state over: a serving certificate from the
// CA key that came with the state, and cluster.json in the new role.
func becomeCoordinator(paths store.Paths, ccfg cluster.Config, advertise string) error {
	if err := cluster.IssueServer(paths, ccfg.NodeID); err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(advertise)
	if err != nil {
		port = strconv.Itoa(cluster.DefaultPort)
	}
	return cluster.Save(paths, cluster.Config{Role: cluster.Coordinator, NodeID: ccfg.NodeID, Coordinator: advertise,
		Listen: ":" + port, CAFingerprint: ccfg.CAFingerprint})
}

func fetchCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	to := fs.String("to", ".", "directory to unpack into")
	pos, err := parse(fs, args)
	if err != nil || len(pos) < 1 || len(pos) > 2 {
		return 64, usageError{"usage: daleq fetch REF [OUTPUT] [--to DIR]"}
	}
	name := ""
	if len(pos) == 2 {
		name = pos[1]
	}
	got, err := cl.Fetch(pos[0], name, *to)
	for _, f := range got {
		fmt.Fprintf(stdout, "%s: %d file(s) into %s\n", f.Name, f.Files, f.Dest)
	}
	if err != nil {
		return 4, err
	}
	return 0, nil
}

// tasksCmd lists the tasks of the project around the current directory.
func tasksCmd(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("tasks", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	if _, err := parse(fs, args); err != nil {
		return 64, err
	}
	dir, _ := os.Getwd()
	tasks, err := project.Tasks(dir)
	if err != nil {
		return 64, usageError{err.Error()}
	}
	if *asJSON {
		if tasks == nil {
			tasks = []project.Task{}
		}
		return 0, printJSON(stdout, tasks)
	}
	if len(tasks) == 0 {
		fmt.Fprintf(stdout, "no tasks: add [tasks.NAME] with a cmd to %s\n", project.File)
		return 0, nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	for _, t := range tasks {
		about := t.Description
		if about == "" {
			about = t.Cmd
		}
		fmt.Fprintf(tw, "%s\t%s\n", t.Name, about)
	}
	return 0, tw.Flush()
}

// binaryReplaced says whether the file at path is no longer the one a process started from (was): another file
// took its place, or its size or time changed. A file that cannot be read counts as unchanged.
func binaryReplaced(path string, was os.FileInfo) bool {
	if was == nil {
		return false
	}
	now, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !os.SameFile(was, now) || now.Size() != was.Size() || !now.ModTime().Equal(was.ModTime())
}
