package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Packaged Windows apps. An app installed as an MSIX package (the Claude desktop app is one) runs with file
// system virtualization, and so does every process it starts, daleq's MCP server and daemon included: whatever
// they create under AppData\Local or AppData\Roaming really goes to
// %LOCALAPPDATA%\Packages\<package>\LocalCache\Local|Roaming\…, visible only inside that package. Windows also
// refuses unix sockets under AppData for those processes, even in a folder that exists for real: bind works,
// connect fails with WSAEINVAL ("An invalid argument was supplied"). The user profile itself, other drives and
// %TEMP% are not virtualized. So daleq's home on Windows is %USERPROFILE%\.daleq, the same path for a daleq run
// from a terminal and one started by a packaged app, and one daemon serves both.

// chooseWindowsRoot picks the home when DALEQ_HOME is unset: the new home once it exists; else a daleq home in the
// old place (%LOCALAPPDATA%\daleq, holding home.id or jobs) as long as it is real, not a packaged app's private
// copy; else the new home. MigrateLegacyHome moves the old home over when nothing runs in it.
func chooseWindowsRoot(newRoot, legacy string, exists func(string) bool, virtualized func(string) bool) string {
	if exists(newRoot) {
		return newRoot
	}
	if isHome(legacy, exists) && !virtualized(legacy) {
		return legacy
	}
	return newRoot
}

// isHome reports whether dir holds a daleq home, rather than only, say, an older service launcher.
func isHome(dir string, exists func(string) bool) bool {
	return exists(filepath.Join(dir, "home.id")) || exists(filepath.Join(dir, "jobs"))
}

// packageOf returns the package whose LocalCache holds final, a path as GetFinalPathNameByHandle reports it
// (\\?\C:\Users\me\AppData\Local\Packages\<package>\LocalCache\Local\daleq), and whether it is in one.
func packageOf(final string) (string, bool) {
	parts := strings.FieldsFunc(final, func(r rune) bool { return r == '\\' || r == '/' })
	for i := 0; i+3 < len(parts); i++ {
		if strings.EqualFold(parts[i], "AppData") && strings.EqualFold(parts[i+1], "Local") &&
			strings.EqualFold(parts[i+2], "Packages") && i+4 < len(parts) && strings.EqualFold(parts[i+4], "LocalCache") {
			return parts[i+3], true
		}
	}
	return "", false
}

// underDir reports whether path is dir or inside it, comparing as Windows does (case-insensitive, either slash).
func underDir(path, dir string) bool {
	if dir == "" {
		return false
	}
	norm := func(s string) string {
		return strings.TrimRight(strings.ToLower(strings.ReplaceAll(filepath.Clean(s), "/", `\`)), `\`)
	}
	p, d := norm(path), norm(dir)
	return p == d || strings.HasPrefix(p, d+`\`)
}

// Virtualization describes a path that a packaged app's file system virtualization redirects.
type Virtualization struct {
	Path    string // as daleq names it
	Backing string // where it really is
	Package string // the package (Claude_pzs8sxrjxfjjc)
}

func (v Virtualization) String() string {
	return fmt.Sprintf("%s is inside the virtualized storage of the packaged app %s (it really is %s, which only that "+
		"app's processes see, and unix sockets do not work there)", v.Path, v.Package, v.Backing)
}

// ErrPackagedStorage marks errors explained by a packaged app's virtualized storage.
var ErrPackagedStorage = errors.New("daleq's home is inside a packaged app's virtualized storage")

// SocketTrouble says why the socket cannot work, or "" when nothing is known to be wrong with it: only on Windows,
// when the home or the socket is in a packaged app's virtualized storage.
func (p Paths) SocketTrouble() string {
	for _, path := range []string{p.Socket(), p.Root} {
		if v, ok := Virtualized(path); ok {
			return fmt.Sprintf("%s. Set DALEQ_HOME to a folder outside AppData, for example %s", v, SuggestedHome())
		}
	}
	return ""
}

// SocketInAppData returns the AppData folder the socket is in, on Windows. Processes started by a packaged app
// (such as the Claude desktop app) cannot use a unix socket there.
func (p Paths) SocketInAppData() (string, bool) { return socketUnderAppData(p.Socket()) }

// ExplainSocketError adds what is known about why the socket failed to err: SocketTrouble, or on Windows a socket
// under AppData or refused with WSAEINVAL.
func (p Paths) ExplainSocketError(err error) error {
	if err == nil {
		return nil
	}
	if t := p.SocketTrouble(); t != "" {
		return fmt.Errorf("%w (%w: %s)", err, ErrPackagedStorage, t)
	}
	if dir, ok := p.SocketInAppData(); ok {
		return fmt.Errorf("%w (the socket %s is under %s, where Windows refuses unix sockets to processes started by a "+
			"packaged app such as the Claude desktop app. Set DALEQ_HOME (or DALEQ_SOCKET) to a folder outside "+
			"AppData, for example %s)", err, p.Socket(), dir, SuggestedHome())
	}
	if isInvalidSocketArg(err) {
		return fmt.Errorf("%w (Windows refused the unix socket %s, as it does in folders a packaged app such as the "+
			"Claude desktop app virtualizes. Set DALEQ_HOME (or DALEQ_SOCKET) to another folder, for example %s)",
			err, p.Socket(), SuggestedHome())
	}
	return err
}
