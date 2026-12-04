package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeRun struct {
	calls []string
	out   string // returned by every call when set
}

func (f *fakeRun) run(name string, args ...string) (string, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if f.out != "" {
		return f.out, nil
	}
	if len(args) > 0 && args[0] == "print" {
		return "gui/501/" + Label + " = {\n\tactive count = 1\n\tstate = running\n\tpid = 4242\n}", nil
	}
	return "", nil
}

var spec = Spec{Exe: "/Users/me/my bin/daleq", Home: "/x/a&b", Path: "/usr/bin:/bin", LogFile: "/x/daemon.log"}

func TestPlist(t *testing.T) {
	p := renderPlist(spec)
	for _, want := range []string{
		"<string>/Users/me/my bin/daleq</string>", "<string>serve</string>", "<string>--standby</string>",
		"<key>KeepAlive</key><true/>", "<key>AbandonProcessGroup</key><true/>",
		"<key>DALEQ_HOME</key><string>/x/a&amp;b</string>", "<key>PATH</key><string>/usr/bin:/bin</string>",
		"<key>StandardErrorPath</key><string>/x/daemon.log</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %s:\n%s", want, p)
		}
	}
	if strings.Contains(renderPlist(Spec{Exe: "/t"}), "EnvironmentVariables") {
		t.Error("empty environment rendered")
	}
}

func TestUnit(t *testing.T) {
	u := renderUnit(Spec{Exe: `/opt/ta"skd`, Home: "/h/50%", Path: "/bin", LogFile: "/h/daemon.log"})
	for _, want := range []string{
		`ExecStart="/opt/ta\"skd" serve --standby`, "KillMode=process", "Restart=always",
		`Environment="DALEQ_HOME=/h/50%%"`, `Environment="PATH=/bin"`, "StandardOutput=append:/h/daemon.log",
		"WantedBy=default.target",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %s:\n%s", want, u)
		}
	}
}

func TestDarwinInstallStatusUninstall(t *testing.T) {
	f := &fakeRun{}
	m := Manager{GOOS: "darwin", HomeDir: t.TempDir(), UID: 501, Run: f.run}
	if installed, _, _ := m.Status(); installed {
		t.Fatal("installed before install")
	}
	file, err := m.Install(spec)
	if err != nil {
		t.Fatal(err)
	}
	if file != filepath.Join(m.HomeDir, "Library/LaunchAgents", Label+".plist") {
		t.Fatal(file)
	}
	if got := strings.Join(f.calls, "\n"); got != "launchctl bootout gui/501/"+Label+"\nlaunchctl bootstrap gui/501 "+file {
		t.Fatal(got)
	}
	installed, line, _ := m.Status()
	if !installed || line != "launchd agent "+Label+": running, pid 4242" {
		t.Fatal(line)
	}
	if _, err := m.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("plist left behind")
	}
}

func TestLinuxInstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	f := &fakeRun{}
	m := Manager{GOOS: "linux", HomeDir: t.TempDir(), Run: f.run}
	file, err := m.Install(spec)
	if err != nil {
		t.Fatal(err)
	}
	if file != filepath.Join(m.HomeDir, ".config/systemd/user", Unit) {
		t.Fatal(file)
	}
	want := "systemctl --user daemon-reload\nsystemctl --user enable daleq.service\nsystemctl --user restart daleq.service"
	if got := strings.Join(f.calls, "\n"); got != want {
		t.Fatal(got)
	}
}

func TestUnsupported(t *testing.T) {
	m := Manager{GOOS: "plan9", Run: (&fakeRun{}).run}
	if _, err := m.Install(spec); err != ErrUnsupported {
		t.Fatal(err)
	}
}

// Windows: a .cmd launcher with the environment, run at logon by a scheduled task.
func TestWindowsInstallStatusUninstall(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	f := &fakeRun{}
	m := Manager{GOOS: "windows", HomeDir: t.TempDir(), Run: f.run}
	file, err := m.Install(spec)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := os.ReadFile(file)
	for _, want := range []string{"\r\n", "serve --standby", "set \"DALEQ_HOME=", "@echo off"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("launcher lacks %q:\n%s", want, text)
		}
	}
	got := strings.Join(f.calls, "\n")
	if !strings.Contains(got, "schtasks /Create /F /SC ONLOGON /RL LIMITED /TN daleq /TR \""+file+"\"") || !strings.Contains(got, "schtasks /Run /TN daleq") {
		t.Fatal(got)
	}
	f.out = "Folder: \\\r\nTaskName:      \\daleq\r\nStatus:        Running\r\n"
	if ok, line, err := m.Status(); err != nil || !ok || !strings.Contains(line, "Running") {
		t.Fatalf("%v %q %v", ok, line, err)
	}
	if _, err := m.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("launcher left behind")
	}
}

// The launchd agent serves the home its plist names in DALEQ_HOME, else the default macOS home; daleq starts it
// (instead of a daemon of its own) only for that home.
func TestDarwinServesHome(t *testing.T) {
	f := &fakeRun{}
	m := Manager{GOOS: "darwin", HomeDir: t.TempDir(), UID: 501, Run: f.run}
	def := filepath.Join(m.HomeDir, "Library", "Application Support", "daleq")
	if m.ServesHome(def) {
		t.Fatal("serves a home before install")
	}
	if _, err := m.Install(Spec{Exe: "/bin/daleq"}); err != nil {
		t.Fatal(err)
	}
	if !m.ServesHome(def) || !m.ServesHome(def+"/") || m.ServesHome("/tmp/other") {
		t.Fatal("default home")
	}
	if _, err := m.Install(spec); err != nil { // DALEQ_HOME=/x/a&b
		t.Fatal(err)
	}
	if !m.ServesHome("/x/a&b") || m.ServesHome(def) {
		t.Fatal("DALEQ_HOME from the plist")
	}
	for _, goos := range []string{"linux", "windows"} {
		if (Manager{GOOS: goos, HomeDir: m.HomeDir, Run: f.run}).ServesHome(def) {
			t.Fatal(goos)
		}
	}
}

func TestDarwinKickstartAndPID(t *testing.T) {
	f := &fakeRun{}
	m := Manager{GOOS: "darwin", HomeDir: t.TempDir(), UID: 501, Run: f.run}
	if err := m.Kickstart(); err != nil {
		t.Fatal(err)
	}
	if got := f.calls[len(f.calls)-1]; got != "launchctl kickstart gui/501/"+Label {
		t.Fatal(got)
	}
	if pid := m.PID(); pid != 4242 {
		t.Fatal(pid)
	}
	if pid := (Manager{GOOS: "linux", Run: f.run}).PID(); pid != 0 {
		t.Fatal(pid)
	}
}
