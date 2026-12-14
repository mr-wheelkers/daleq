// Package service installs daleq's daemon as a per-user service: a launchd agent on macOS, a systemd user unit on
// Linux, a scheduled task at logon on Windows (running a small .cmd launcher). It is optional: any daleq call starts the daemon on demand. The service runs `daleq serve --standby`, so
// when a daemon started on demand already runs, the service waits and takes over once it exits instead of
// failing in a restart loop. Stopping the service stops only the daemon; jobs keep running under their
// supervisors, as with any daemon restart.
package service

import (
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Label is the launchd label; Unit the systemd unit name.
const (
	Label = "io.github.mr-wheelkers.daleq"
	Unit  = "daleq.service"
)

// Spec is what the service runs.
type Spec struct {
	Exe     string // absolute path of the daleq binary
	Home    string // DALEQ_HOME, or "" for the default
	Path    string // PATH for the daemon: notify commands (e.g. the "claude" preset) run with it
	LogFile string // daemon.log
}

// Runner runs a command and returns its combined output; tests replace it.
type Runner func(name string, args ...string) (string, error)

func execRunner(name string, args ...string) (string, error) {
	out, err := proc.Hidden(exec.Command(name, args...)).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Manager installs and inspects the service for one OS.
type Manager struct {
	GOOS    string
	HomeDir string // the user's home directory
	UID     int
	Run     Runner
}

// Default is the manager for this machine.
func Default() Manager {
	home, _ := os.UserHomeDir()
	return Manager{GOOS: runtime.GOOS, HomeDir: home, UID: os.Getuid(), Run: execRunner}
}

// ErrUnsupported is returned on systems without a supported service manager.
var ErrUnsupported = errors.New("daleq service supports macOS (launchd), Linux (systemd --user) and Windows (Task Scheduler); elsewhere the daemon starts on demand")

// Task is the Windows scheduled task's name.
const Task = "daleq"

// File is where the service definition goes.
func (m Manager) File() (string, error) {
	switch m.GOOS {
	case "darwin":
		return filepath.Join(m.HomeDir, "Library", "LaunchAgents", Label+".plist"), nil
	case "linux":
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if cfg == "" {
			cfg = filepath.Join(m.HomeDir, ".config")
		}
		return filepath.Join(cfg, "systemd", "user", Unit), nil
	case "windows":
		// Next to daleq's default home, out of AppData: written from a packaged app (the Claude desktop app), a file
		// under AppData would land in that app's private storage, where the scheduled task cannot find it.
		return filepath.Join(m.HomeDir, ".daleq", "daleq-service.cmd"), nil
	}
	return "", ErrUnsupported
}

// legacyFile is where an older daleq put the Windows launcher.
func (m Manager) legacyFile() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = filepath.Join(m.HomeDir, "AppData", "Local")
	}
	return filepath.Join(base, "daleq", "daleq-service.cmd")
}

// removeLegacyFile removes an older daleq's Windows launcher, and its folder when nothing else is left in it.
func (m Manager) removeLegacyFile() {
	if m.GOOS != "windows" {
		return
	}
	if old := m.legacyFile(); os.Remove(old) == nil {
		_ = os.Remove(filepath.Dir(old))
	}
}

// Render returns the service definition.
func (m Manager) Render(s Spec) (string, error) {
	switch m.GOOS {
	case "darwin":
		return renderPlist(s), nil
	case "linux":
		return renderUnit(s), nil
	case "windows":
		return renderCmd(s), nil
	}
	return "", ErrUnsupported
}

// renderCmd is the launcher the scheduled task runs: the environment, then serve --standby (which waits for a
// daemon started on demand and takes over when it exits).
func renderCmd(s Spec) string {
	var b strings.Builder
	b.WriteString("@echo off\r\nrem daleq daemon, started at logon by the scheduled task \"" + Task + "\"\r\n")
	for _, kv := range env(s) {
		b.WriteString("set \"" + kv[0] + "=" + kv[1] + "\"\r\n")
	}
	line := "\"" + s.Exe + "\" serve --standby"
	if s.LogFile != "" {
		line += " >> \"" + s.LogFile + "\" 2>&1"
	}
	b.WriteString(line + "\r\n")
	return b.String()
}

// ResolveExe is the absolute, symlink-free path of the running binary; a `go run` binary is refused, since it
// is deleted when go run exits.
func ResolveExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if strings.Contains(exe, string(filepath.Separator)+"go-build") {
		return "", fmt.Errorf("%s is a temporary go run binary: install daleq first (scripts/install.sh)", exe)
	}
	return exe, nil
}

// Install writes the service definition and (re)starts the service.
func (m Manager) Install(s Spec) (string, error) {
	file, err := m.File()
	if err != nil {
		return "", err
	}
	text, err := m.Render(s)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		return "", err
	}
	switch m.GOOS {
	case "darwin":
		_, _ = m.Run("launchctl", "bootout", m.target()) // not loaded yet is fine
		if out, err := m.Run("launchctl", "bootstrap", m.domain(), file); err != nil {
			return file, fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
		}
	case "linux":
		for _, args := range [][]string{{"daemon-reload"}, {"enable", Unit}, {"restart", Unit}} {
			if out, err := m.Run("systemctl", append([]string{"--user"}, args...)...); err != nil {
				return file, fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, out)
			}
		}
	case "windows":
		if out, err := m.Run("schtasks", "/Create", "/F", "/SC", "ONLOGON", "/RL", "LIMITED", "/TN", Task, "/TR", "\""+file+"\""); err != nil {
			return file, fmt.Errorf("schtasks /Create: %v: %s", err, out)
		}
		if out, err := m.Run("schtasks", "/Run", "/TN", Task); err != nil {
			return file, fmt.Errorf("schtasks /Run: %v: %s", err, out)
		}
		m.removeLegacyFile() // the task runs the new launcher now
	}
	return file, nil
}

// Uninstall stops the service and removes its definition. The daemon stops with it; jobs keep running, and the
// next daleq call starts a daemon on demand again.
func (m Manager) Uninstall() (string, error) {
	file, err := m.File()
	if err != nil {
		return "", err
	}
	switch m.GOOS {
	case "darwin":
		_, _ = m.Run("launchctl", "bootout", m.target())
	case "linux":
		_, _ = m.Run("systemctl", "--user", "disable", "--now", Unit)
	case "windows":
		_, _ = m.Run("schtasks", "/End", "/TN", Task)
		_, _ = m.Run("schtasks", "/Delete", "/F", "/TN", Task)
		m.removeLegacyFile()
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return file, err
	}
	if m.GOOS == "linux" {
		_, _ = m.Run("systemctl", "--user", "daemon-reload")
	}
	return file, nil
}

// Status describes the service in one line; installed is false when there is no service definition.
func (m Manager) Status() (installed bool, line string, err error) {
	file, err := m.File()
	if err != nil {
		return false, "", err
	}
	_, err = os.Stat(file)
	if err != nil && m.GOOS == "windows" {
		_, err = os.Stat(m.legacyFile()) // installed by an older daleq
	}
	if err != nil {
		return false, "not installed (the daemon starts on demand)", nil
	}
	switch m.GOOS {
	case "darwin":
		out, err := m.Run("launchctl", "print", m.target())
		if err != nil {
			return true, "installed at " + file + " but not loaded (daleq service install loads it)", nil
		}
		state, pid := field(out, "state"), field(out, "pid")
		line = "launchd agent " + Label + ": " + orDash(state)
		if pid != "" {
			line += ", pid " + pid
		}
		return true, line, nil
	case "windows":
		out, err := m.Run("schtasks", "/Query", "/TN", Task, "/FO", "LIST")
		if err != nil {
			return true, "launcher at " + file + " but no scheduled task (daleq service install creates it)", nil
		}
		status := ""
		for _, l := range strings.Split(out, "\n") {
			if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "Status" {
				status = strings.TrimSpace(v)
			}
		}
		return true, "scheduled task " + Task + " (at logon): " + orDash(status), nil
	default:
		out, _ := m.Run("systemctl", "--user", "is-active", Unit)
		return true, "systemd user unit " + Unit + ": " + orDash(out), nil
	}
}

// ServesHome reports whether an installed launchd agent serves the daleq home root: the DALEQ_HOME its plist sets,
// else the default macOS home. It is false on other systems.
func (m Manager) ServesHome(root string) bool {
	if m.GOOS != "darwin" || root == "" {
		return false
	}
	file, err := m.File()
	if err != nil {
		return false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	home := filepath.Join(m.HomeDir, "Library", "Application Support", "daleq")
	if chosen := store.ChosenRoot(home); chosen != "" {
		home = chosen // daleq home moved it: the agent's daemon finds it the same way
	}
	const key = "<key>DALEQ_HOME</key><string>"
	if _, rest, ok := strings.Cut(string(data), key); ok {
		if v, _, ok := strings.Cut(rest, "</string>"); ok {
			home = html.UnescapeString(v)
		}
	}
	return filepath.Clean(home) == filepath.Clean(root)
}

// PinsHome reports whether the installed service sets DALEQ_HOME, which would keep its daemon in that folder
// whatever `daleq home` chooses; file is the service's file.
func (m Manager) PinsHome() (bool, string) {
	file, err := m.File()
	if err != nil {
		return false, ""
	}
	data, err := os.ReadFile(file)
	return err == nil && strings.Contains(string(data), "DALEQ_HOME"), file
}

// Kickstart asks launchd to start the agent now (a no-op while it runs). macOS only.
func (m Manager) Kickstart() error {
	if m.GOOS != "darwin" {
		return ErrUnsupported
	}
	if out, err := m.Run("launchctl", "kickstart", m.target()); err != nil {
		return fmt.Errorf("launchctl kickstart: %v: %s", err, out)
	}
	return nil
}

// PID is the pid of the launchd agent's process, or 0 when it is not running, not loaded, or not on macOS.
func (m Manager) PID() int {
	if m.GOOS != "darwin" {
		return 0
	}
	out, err := m.Run("launchctl", "print", m.target())
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(field(out, "pid"))
	return pid
}

func (m Manager) domain() string { return "gui/" + strconv.Itoa(m.UID) }
func (m Manager) target() string { return m.domain() + "/" + Label }

// field finds "key = value" in launchctl print output (top-level keys are indented by one tab).
func field(out, key string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "\t"+key+" = ") {
			return strings.TrimSpace(strings.TrimPrefix(l, "\t"+key+" = "))
		}
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func env(s Spec) [][2]string {
	var e [][2]string
	if s.Home != "" {
		e = append(e, [2]string{"DALEQ_HOME", s.Home})
	}
	if s.Path != "" {
		e = append(e, [2]string{"PATH", s.Path})
	}
	return e
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

func renderPlist(s Spec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + Label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlEscape(s.Exe) + `</string>
		<string>serve</string>
		<string>--standby</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>5</integer>
	<!-- supervisors are detached, but never let launchd reap jobs when the daemon stops -->
	<key>AbandonProcessGroup</key><true/>
	<key>ProcessType</key><string>Background</string>
`)
	if e := env(s); len(e) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		for _, kv := range e {
			b.WriteString("\t\t<key>" + kv[0] + "</key><string>" + xmlEscape(kv[1]) + "</string>\n")
		}
		b.WriteString("\t</dict>\n")
	}
	if s.LogFile != "" {
		b.WriteString("\t<key>StandardOutPath</key><string>" + xmlEscape(s.LogFile) + "</string>\n")
		b.WriteString("\t<key>StandardErrorPath</key><string>" + xmlEscape(s.LogFile) + "</string>\n")
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// systemdQuote quotes a value for ExecStart / Environment: double quotes, backslash escapes, and %% for %.
func systemdQuote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(s)
	return `"` + s + `"`
}

func renderUnit(s Spec) string {
	var b strings.Builder
	b.WriteString(`[Unit]
Description=daleq daemon (local task runner for coding agents)

[Service]
ExecStart=` + systemdQuote(s.Exe) + ` serve --standby
Restart=always
RestartSec=2
# Stop only the daemon: the job supervisors it started live in this cgroup too and must keep running.
KillMode=process
`)
	for _, kv := range env(s) {
		b.WriteString("Environment=" + systemdQuote(kv[0]+"="+kv[1]) + "\n")
	}
	if s.LogFile != "" {
		b.WriteString("StandardOutput=append:" + strings.ReplaceAll(s.LogFile, "%", "%%") + "\n")
		b.WriteString("StandardError=append:" + strings.ReplaceAll(s.LogFile, "%", "%%") + "\n")
	}
	b.WriteString(`
[Install]
WantedBy=default.target
`)
	return b.String()
}
