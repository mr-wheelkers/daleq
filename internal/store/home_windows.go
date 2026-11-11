//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// wsaeinval is what connect (and sometimes bind) return for a unix socket in a folder Windows will not put one in.
const wsaeinval = syscall.Errno(10022)

func isInvalidSocketArg(err error) bool { return errors.Is(err, wsaeinval) }

// SuggestedHome is the home to suggest when the current one cannot work.
func SuggestedHome() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".daleq")
}

func localAppData() string {
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "AppData", "Local")
}

// LegacyHome is where daleq kept its home on Windows before it moved to %USERPROFILE%\.daleq.
func LegacyHome() string { return filepath.Join(localAppData(), "daleq") }

func windowsDefaultRoot() string {
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	virtualized := func(p string) bool { _, ok := Virtualized(p); return ok }
	return chooseWindowsRoot(SuggestedHome(), LegacyHome(), exists, virtualized)
}

func socketUnderAppData(sock string) (string, bool) {
	if underDir(sock, os.TempDir()) {
		return "", false // %LOCALAPPDATA%\Temp is not virtualized, and sockets work there
	}
	appData := filepath.Dir(localAppData()) // C:\Users\me\AppData
	if underDir(sock, appData) {
		return appData, true
	}
	if r := os.Getenv("APPDATA"); r != "" && underDir(sock, r) {
		return r, true
	}
	return "", false
}

// finalPath is where an existing file or directory really is, after reparse points and the file system filters
// that virtualize packaged apps' AppData.
func finalPath(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			s := windows.UTF16ToString(buf[:n])
			s = strings.TrimPrefix(s, `\\?\UNC\`)
			return strings.TrimPrefix(s, `\\?\`), nil
		}
		buf = make([]uint16, n+1)
	}
}

// Virtualized reports whether path (or, when it does not exist yet, its nearest existing parent) is redirected
// into a packaged app's private storage, and where it really is.
func Virtualized(path string) (Virtualization, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Virtualization{}, false
	}
	rest := ""
	for dir := abs; ; {
		if _, err := os.Stat(dir); err == nil {
			final, err := finalPath(dir)
			if err != nil {
				return Virtualization{}, false
			}
			pkg, ok := packageOf(final)
			if !ok {
				return Virtualization{}, false
			}
			if _, named := packageOf(abs); named {
				return Virtualization{}, false // DALEQ_HOME names the package's folder itself: nothing hidden
			}
			return Virtualization{Path: path, Backing: filepath.Join(final, rest), Package: pkg}, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Virtualization{}, false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// MigrateLegacyHome moves the old home (%LOCALAPPDATA%\daleq) to %USERPROFILE%\.daleq, once, when DALEQ_HOME is
// unset, the new home does not exist yet, the old one is real (not a packaged app's private copy) and nothing runs
// in it: no daemon, no job's supervisor. Otherwise it leaves everything as is and DefaultRoot keeps using the old
// home until a later call can move it. It returns the paths moved, if any.
func MigrateLegacyHome() (from, to string, err error) {
	if os.Getenv("DALEQ_HOME") != "" {
		return "", "", nil
	}
	legacy, newRoot := LegacyHome(), SuggestedHome()
	if DefaultRoot() != legacy {
		return "", "", nil
	}
	old := Paths{Root: legacy}
	if proc.LockHeld(old.DaemonLock()) {
		return "", "", nil
	}
	entries, _ := os.ReadDir(old.Jobs())
	for _, e := range entries {
		if e.IsDir() && proc.LockHeld(old.SupervisorLock(e.Name())) {
			return "", "", nil
		}
	}
	if err := os.Rename(legacy, newRoot); err != nil {
		return "", "", fmt.Errorf("move daleq's home from %s to %s: %w", legacy, newRoot, err)
	}
	// `daleq service install` kept its launcher in the old home, and the scheduled task still runs it from there:
	// leave a copy until the service is installed again (which puts it next to the new home and removes this one).
	if data, err := os.ReadFile(filepath.Join(newRoot, serviceLauncher)); err == nil {
		if os.MkdirAll(legacy, 0o700) == nil {
			_ = os.WriteFile(filepath.Join(legacy, serviceLauncher), data, 0o644)
		}
	}
	return legacy, newRoot, nil
}

// serviceLauncher is the file `daleq service install` runs at logon on Windows (internal/service).
const serviceLauncher = "daleq-service.cmd"

// LegacyLauncherOnly reports whether the old home holds nothing but an older service launcher.
func LegacyLauncherOnly() bool {
	entries, err := os.ReadDir(LegacyHome())
	return err == nil && len(entries) == 1 && entries[0].Name() == serviceLauncher
}
