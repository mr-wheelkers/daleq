//go:build !windows

package store

// Packaged-app virtualization and AppData exist only on Windows; see home.go.

func isInvalidSocketArg(error) bool { return false }

// SuggestedHome is the home to suggest when the current one cannot work.
func SuggestedHome() string { return DefaultRoot() }

// LegacyHome is where an older daleq kept its home; on this OS it never moved.
func LegacyHome() string { return "" }

func windowsDefaultRoot() string { return "" }

func socketUnderAppData(string) (string, bool) { return "", false }

// Virtualized reports whether path is redirected into a packaged app's private storage: never, here.
func Virtualized(string) (Virtualization, bool) { return Virtualization{}, false }

// MigrateLegacyHome moves an older daleq's home; there is none to move on this OS.
func MigrateLegacyHome() (from, to string, err error) { return "", "", nil }

// LegacyLauncherOnly reports whether the old home holds nothing but an older service launcher: never, here.
func LegacyLauncherOnly() bool { return false }
