package server

import (
	"runtime/debug"
	"strconv"
	"sync"
)

// Build identifies the exact build of this binary: the VCS revision it was built from (12 hex digits) with
// "-dirty" when the tree had uncommitted changes, or the module version for a `go install pkg@version` build.
// It is "" when the toolchain recorded neither (go run, go test, -buildvcs=false). Two binaries with the same
// Version but a different Build are different builds; ping reports it so doctor can tell a stale daemon.
var Build = sync.OnceValue(func() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	return buildID(bi)
})

func buildID(bi *debug.BuildInfo) string {
	var rev string
	dirty := false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
		return ""
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return rev
}

// VersionLine is "0.1.0 (schema 1, build e49e416c1d2a)"; the build reads "unknown" when it was not recorded.
func VersionLine(version string, schema int, build string) string {
	if build == "" {
		build = "unknown"
	}
	return version + " (schema " + strconv.Itoa(schema) + ", build " + build + ")"
}
