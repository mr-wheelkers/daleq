//go:build windows

package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Resolve finds the executable a job means by a tool name. On Windows, "bash" and "sh" on PATH are usually
// C:\Windows\System32\bash.exe or WindowsApps\bash.exe: launchers that run the command inside WSL, a Linux machine
// with other files, tools and path rules. A Windows job that asks for bash means Git Bash, which is also the shell
// Claude Code uses on Windows. So bash and sh are, in order: $DALEQ_BASH (or Claude Code's
// $CLAUDE_CODE_GIT_BASH_PATH), Git for Windows' own, then any other on PATH that is not a WSL launcher. "" means
// none was found. Other names resolve through PATH as usual.
func Resolve(name string) string {
	if name != "bash" && name != "sh" {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		return ""
	}
	for _, env := range []string{"DALEQ_BASH", "CLAUDE_CODE_GIT_BASH_PATH"} {
		if p := os.Getenv(env); p != "" && isFile(p) {
			if name == "sh" { // the sh next to that bash, if there is one
				if sh := filepath.Join(filepath.Dir(p), "sh.exe"); isFile(sh) {
					return sh
				}
			}
			return p
		}
	}
	for _, root := range gitRoots() {
		for _, dir := range []string{"bin", `usr\bin`} {
			if p := filepath.Join(root, dir, name+".exe"); isFile(p) {
				return p
			}
		}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || isWSLLauncherDir(dir) {
			continue
		}
		if p := filepath.Join(dir, name+".exe"); isFile(p) {
			return p
		}
	}
	return ""
}

// gitRoots are the likely Git for Windows installations: the one whose git.exe is on PATH (…\Git\cmd\git.exe or
// …\Git\mingw64\bin\git.exe), then the default locations.
func gitRoots() []string {
	var roots []string
	if g, err := exec.LookPath("git"); err == nil {
		dir := filepath.Dir(g)
		roots = append(roots, filepath.Dir(dir), filepath.Dir(filepath.Dir(dir)))
	}
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "LOCALAPPDATA"} {
		if base := os.Getenv(env); base != "" {
			roots = append(roots, filepath.Join(base, "Git"), filepath.Join(base, "Programs", "Git"))
		}
	}
	return roots
}

// isWSLLauncherDir: System32 (bash.exe, wsl.exe) and WindowsApps (the Store's app aliases) hold WSL launchers.
func isWSLLauncherDir(dir string) bool {
	d := strings.ToLower(filepath.Clean(dir))
	if sys := os.Getenv("SystemRoot"); sys != "" && strings.HasPrefix(d, strings.ToLower(filepath.Clean(sys))) {
		return true
	}
	return strings.HasSuffix(d, `\microsoft\windowsapps`)
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}
