// Package capability is daleq's catalog of tools a machine may have, and the matching of a job's needs against a
// node's capabilities.
//
// The catalog is written by hand, never decided at scheduling time: each entry says how to detect the tool and
// its version, on which operating systems it can exist at all, and what else it requires. That is what lets the
// scheduler tell a job that can never run in this cluster ("xcode" with no macOS node) from one that needs
// something installed ("go" missing on a Linux node) from one that only has to wait.
package capability

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Entry is one tool in the catalog.
type Entry struct {
	Name     string
	Detect   []string // command and arguments that print the version
	Version  string   // regex whose first group is the version in Detect's output ("" = presence only)
	OS       []string // where it can exist at all (empty = everywhere)
	Requires []string // other capabilities it needs
	Note     string   // a gotcha worth telling the user
	Files    []string // instead of running Detect: present when any of these exists (%VAR% expanded)
	// NeedVersion: present only when Version matched (a probe that runs fine without the tool, like vswhere).
	NeedVersion bool
}

// Catalog is the built-in list. Plugins and users can add tags of their own; anything not in the catalog is
// matched by name only.
var Catalog = []Entry{
	{Name: "git", Detect: []string{"git", "--version"}, Version: `git version (\d+(?:\.\d+)+)`},
	{Name: "go", Detect: []string{"go", "version"}, Version: `go(\d+(?:\.\d+)+)`},
	{Name: "python3", Detect: []string{"python3", "--version"}, Version: `Python (\d+(?:\.\d+)+)`},
	{Name: "node", Detect: []string{"node", "--version"}, Version: `v(\d+(?:\.\d+)+)`},
	{Name: "java", Detect: []string{"java", "-version"}, Version: `version "(\d+(?:\.\d+)*)`},
	{Name: "docker", Detect: []string{"docker", "--version"}, Version: `version (\d+(?:\.\d+)+)`,
		Note: "Docker Desktop on macOS and Windows has license terms; native on Linux"},
	{Name: "xcode", Detect: []string{"xcodebuild", "-version"}, Version: `Xcode (\d+(?:\.\d+)+)`, OS: []string{"darwin"},
		Note: "macOS only; installed by hand (App Store or xcodes), about 40 GB"},
	{Name: "ios-sim", Detect: []string{"xcrun", "simctl", "help"}, OS: []string{"darwin"}, Requires: []string{"xcode"},
		Note: "needs Xcode; simulator runtimes are downloaded per iOS version"},
	{Name: "android-sdk", Detect: []string{"sdkmanager", "--version"}, Version: `(\d+(?:\.\d+)+)`,
		Note: "x86 emulator images are slow on ARM; Linux needs KVM"},
	{Name: "cuda", Detect: []string{"nvcc", "--version"}, Version: `release (\d+(?:\.\d+)+)`, OS: []string{"linux", "windows"},
		Note: "needs an NVIDIA GPU"},
	{Name: "directx", OS: []string{"windows"}, Files: []string{`%SystemRoot%\System32\d3d12.dll`, `%SystemRoot%\System32\d3d11.dll`},
		Note: "Windows only; depends on the GPU driver"}, // never run dxdiag: it opens a window
	{Name: "powershell", Detect: []string{"powershell", "-NoLogo", "-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()"},
		Version: `(\d+(?:\.\d+)+)`, OS: []string{"windows"}},
	{Name: "bash", Detect: []string{"bash", "--version"}, Version: `version (\d+(?:\.\d+)+)`},
	{Name: "cc", Detect: []string{"gcc", "--version"}, Version: `(\d+\.\d+(?:\.\d+)?)`,
		Note: "a C compiler for cgo (go test -race): gcc, or Apple's clang behind gcc on macOS (xcode-select --install)"},
	{Name: "pwsh", Detect: []string{"pwsh", "-NoLogo", "-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()"},
		Version: `(\d+(?:\.\d+)+)`},
	// Access: what this machine can reach or sign with. Only presence is detected, locally (no network), and no
	// secret ever leaves the machine; jobs ask for them with --needs (e.g. a deploy step needs ssh-key).
	{Name: "ssh-key", Files: []string{"~/.ssh/id_ed25519", "~/.ssh/id_ecdsa", "~/.ssh/id_rsa"}},
	{Name: "gh-auth", Detect: []string{"gh", "auth", "token"}, Note: "GitHub CLI logged in (gh auth login)"},
	{Name: "codesign", Detect: []string{"security", "find-identity", "-v", "-p", "codesigning"},
		Version: `([1-9]\d*) valid identit`, NeedVersion: true, OS: []string{"darwin"},
		Note: "macOS code-signing identities in the keychain (the version is how many)"},
	{Name: "ios-profiles", OS: []string{"darwin"},
		Files: []string{"~/Library/MobileDevice/Provisioning Profiles", "~/Library/Developer/Xcode/UserData/Provisioning Profiles"},
		Note:  "iOS provisioning profiles installed"},
	{Name: "visual-studio", Detect: []string{`%ProgramFiles(x86)%\Microsoft Visual Studio\Installer\vswhere.exe`, "-latest", "-property", "catalog_productDisplayVersion"},
		Version: `(\d+(?:\.\d+)+)`, NeedVersion: true, OS: []string{"windows"}},
}

// Lookup finds a catalog entry.
func Lookup(name string) (Entry, bool) {
	for _, e := range Catalog {
		if e.Name == name {
			return e, true
		}
	}
	return Entry{}, false
}

// Names lists the catalog's tools.
func Names() []string {
	out := make([]string, 0, len(Catalog))
	for _, e := range Catalog {
		out = append(out, e.Name)
	}
	return out
}

// PossibleOn reports whether a capability can exist on an OS at all.
func PossibleOn(name, goos string) bool {
	e, ok := Lookup(name)
	if !ok {
		return true
	}
	if len(e.OS) > 0 && !contains(e.OS, goos) {
		return false
	}
	for _, r := range e.Requires {
		if !PossibleOn(r, goos) {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Detect runs every catalog entry that can exist on this OS and returns what is present: name → version ("" when
// the tool has no version to report).
func Detect() map[string]string {
	out := map[string]string{}
	for _, e := range Catalog {
		if len(e.OS) > 0 && !contains(e.OS, runtime.GOOS) {
			continue
		}
		if v, ok := detect(e); ok {
			out[e.Name] = v
		}
	}
	for name := range out { // a capability whose requirements are missing is not usable
		e, _ := Lookup(name)
		for _, r := range e.Requires {
			if _, ok := out[r]; !ok {
				delete(out, name)
			}
		}
	}
	return out
}

// DetectOnly detects just the named catalog tools on this machine, for a fresh answer between full detections.
// Names outside the catalog, or impossible on this OS, are left out of both results. present[name] is false for a
// catalog tool that is not here.
//
// path is the PATH to look the tools up in (a job's, so a venv's or mise's python is the one checked); "" means
// this process's.
func DetectOnly(names []string, path string) (versions map[string]string, present map[string]bool) {
	versions, present = map[string]string{}, map[string]bool{}
	for _, name := range names {
		e, ok := Lookup(name)
		if !ok || (len(e.OS) > 0 && !contains(e.OS, runtime.GOOS)) {
			continue
		}
		if _, done := present[name]; done {
			continue
		}
		v, ok := detectIn(e, path)
		present[name] = ok
		if ok {
			versions[name] = v
		}
	}
	return versions, present
}

// NeedNames returns the tool names of needs ("go>=1.23" → "go"), skipping malformed ones.
func NeedNames(needs []string) []string {
	var out []string
	for _, n := range needs {
		if nd, err := ParseNeed(n); err == nil {
			out = append(out, nd.Name)
		}
	}
	return out
}

func detect(e Entry) (string, bool) { return detectIn(e, "") }

func detectIn(e Entry, path string) (string, bool) {
	if len(e.Files) > 0 {
		for _, f := range e.Files {
			if _, err := os.Stat(expandWin(f)); err == nil {
				return "", true
			}
		}
		return "", false
	}
	bin := expandWin(e.Detect[0])
	switch {
	case filepath.IsAbs(bin):
		if _, err := exec.LookPath(bin); err != nil {
			return "", false
		}
	case path != "" && !(runtime.GOOS == "windows" && (bin == "bash" || bin == "sh")):
		if bin = proc.LookIn(path, bin); bin == "" {
			return "", false
		}
	default:
		// The same lookup jobs use: on Windows, "bash" is Git Bash, never the WSL launcher.
		if bin = proc.Resolve(bin); bin == "" {
			return "", false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := proc.Hidden(exec.CommandContext(ctx, bin, e.Detect[1:]...))
	if path != "" { // shims (pyenv, asdf, mise) look at PATH themselves
		cmd.Env = append(os.Environ(), "PATH="+path)
	}
	out, err := cmd.CombinedOutput()
	if e.Version == "" {
		return "", err == nil
	}
	m := regexp.MustCompile(e.Version).FindSubmatch(out)
	if m == nil {
		if err != nil || e.NeedVersion {
			return "", false
		}
		return "", true // present, version unknown
	}
	return string(m[1]), true
}

var winVar = regexp.MustCompile(`%([A-Za-z0-9_()]+)%`)

// expandWin expands %VAR% (Windows style) from the environment, and a leading ~/ to the home directory.
func expandWin(s string) string {
	if strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			s = filepath.Join(home, filepath.FromSlash(s[2:]))
		}
	}
	return winVar.ReplaceAllStringFunc(s, func(m string) string { return os.Getenv(m[1 : len(m)-1]) })
}

// GitAccessKey names access to a git remote, without any credentials that may be in its URL.
func GitAccessKey(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		u.User = nil
		return "git:" + u.Host + u.Path
	}
	if at := strings.LastIndex(remote, "@"); at >= 0 { // scp-like: git@github.com:owner/repo.git
		remote = remote[at+1:]
	}
	return "git:" + remote
}

// Need is one parsed requirement, e.g. "go>=1.23".
type Need struct {
	Name string
	Op   string // "", ">=", ">", "=", "<", "<="
	Ver  string
}

var needRE = regexp.MustCompile(`^([A-Za-z0-9_.+-]+?)\s*(?:(>=|<=|==|=|>|<)\s*([0-9][0-9.]*))?$`)

// ParseNeed parses "name", "name>=1.2", "name=3".
func ParseNeed(s string) (Need, error) {
	m := needRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return Need{}, fmt.Errorf("need %q: use NAME or NAME>=VERSION", s)
	}
	op := m[2]
	if op == "==" {
		op = "="
	}
	return Need{Name: m[1], Op: op, Ver: m[3]}, nil
}

func (n Need) String() string { return n.Name + n.Op + n.Ver }

// Satisfied reports whether a node's capabilities meet the need.
func (n Need) Satisfied(caps map[string]string) bool {
	v, ok := caps[n.Name]
	if !ok {
		return false
	}
	if n.Op == "" {
		return true
	}
	if v == "" {
		return false // a version is asked for and none is known
	}
	c := Compare(v, n.Ver)
	switch n.Op {
	case ">=":
		return c >= 0
	case ">":
		return c > 0
	case "=":
		return c == 0 || strings.HasPrefix(v+".", n.Ver+".")
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	}
	return false
}

// Compare compares dotted versions numerically: -1, 0 or 1.
func Compare(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Sorted lists capabilities as "name version" for display.
func Sorted(caps map[string]string) []string {
	out := make([]string, 0, len(caps))
	for k, v := range caps {
		if v != "" {
			k += " " + v
		}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
