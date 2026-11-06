package server

import (
	"runtime/debug"
	"testing"
)

func TestBuildID(t *testing.T) {
	rev := debug.BuildSetting{Key: "vcs.revision", Value: "e49e416c1d2a3b4c5d6e7f8091a2b3c4d5e6f708"}
	for _, c := range []struct {
		name string
		bi   debug.BuildInfo
		want string
	}{
		{"clean", debug.BuildInfo{Settings: []debug.BuildSetting{rev, {Key: "vcs.modified", Value: "false"}}}, "e49e416c1d2a"},
		{"dirty", debug.BuildInfo{Settings: []debug.BuildSetting{rev, {Key: "vcs.modified", Value: "true"}}}, "e49e416c1d2a-dirty"},
		{"go install @version", debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}, "v0.1.0"},
		{"go run", debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, ""},
	} {
		if got := buildID(&c.bi); got != c.want {
			t.Errorf("%s: buildID = %q, want %q", c.name, got, c.want)
		}
	}
	if got := VersionLine("0.1.0", 1, "e49e416c1d2a"); got != "0.1.0 (schema 1, build e49e416c1d2a)" {
		t.Errorf("VersionLine = %q", got)
	}
	if got := VersionLine("0.1.0", 1, ""); got != "0.1.0 (schema 1, build unknown)" {
		t.Errorf("VersionLine without a build = %q", got)
	}
}
