package capability

import "testing"

func TestNeeds(t *testing.T) {
	caps := map[string]string{"go": "1.23.2", "git": "2.45.0", "ios-sim": ""}
	for s, want := range map[string]bool{
		"go": true, "go>=1.23": true, "go>=1.24": false, "go>1.23": true, "go=1.23": true, "go<1.23": false,
		"git<=2.45": true, "ios-sim": true, "ios-sim>=1": false, "python3": false,
	} {
		n, err := ParseNeed(s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if got := n.Satisfied(caps); got != want {
			t.Errorf("%s on %v = %v, want %v", s, caps, got, want)
		}
	}
	for _, bad := range []string{"", "go>=", ">=1.2", "go >= x"} {
		if _, err := ParseNeed(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestPossibleOn(t *testing.T) {
	cases := []struct {
		name, os string
		want     bool
	}{
		{"xcode", "darwin", true}, {"xcode", "linux", false}, {"ios-sim", "windows", false},
		{"directx", "windows", true}, {"directx", "darwin", false}, {"go", "linux", true}, {"my-tag", "linux", true},
	}
	for _, c := range cases {
		if got := PossibleOn(c.name, c.os); got != c.want {
			t.Errorf("%s on %s = %v", c.name, c.os, got)
		}
	}
}

func TestCompare(t *testing.T) {
	if Compare("1.10", "1.9") != 1 || Compare("1.2", "1.2.0") != 0 || Compare("3", "10") != -1 {
		t.Fatal("numeric comparison")
	}
}

func TestGitAccessKeyDropsCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:ghp_secret@github.com/o/r.git": "git:github.com/o/r.git",
		"https://github.com/o/r.git":                 "git:github.com/o/r.git",
		"git@github.com:o/r.git":                     "git:github.com:o/r.git",
		"/srv/git/r.git":                             "git:/srv/git/r.git",
	} {
		if got := GitAccessKey(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}
