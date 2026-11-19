package project

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func TestParseGuard(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		tests   bool
		protect []string
		err     string
	}{
		{"empty", "", false, nil, ""},
		{"no table", "[env]\nA = \"1\"\n", false, nil, ""},
		{"on", "[guard]\ntests = true\n", true, nil, ""},
		{"off", "[guard]\ntests = false\n", false, nil, ""},
		{"patterns", "[guard]\ntests = true\nprotect = [\"fixtures/**\", \"*.approved.txt\"]\n", true, []string{"fixtures/**", "*.approved.txt"}, ""},
		{"one pattern as a string", "[guard]\nprotect = \"fixtures/**\"\n", false, []string{"fixtures/**"}, ""},
		{"comments and other tables", "# top\n[env]\nA = \"1\"\n[guard] # the test guard\n# on\ntests = true # yes\n[defaults]\nweight = 2\n", true, nil, ""},
		{"dotted key", "guard.tests = true\n[env]\nA = \"1\"\n", true, nil, ""},
		{"a key of another table", "[defaults]\ntests = true\n", false, nil, ""},
		{"a mistake in another table", "[env]\nthis is not toml\n[guard]\ntests = true\n", true, nil, ""},
		{"an unknown key is skipped", "[guard]\ntests = true\nfuture = 3\n", true, nil, ""},
		{"not a boolean", "[guard]\ntests = \"yes\"\n", false, nil, "guard.tests must be true or false"},
		{"not a pattern list", "[guard]\nprotect = 3\n", false, nil, "guard.protect must be a string or an array of strings"},
		{"an empty pattern", "[guard]\nprotect = [\"\"]\n", false, nil, "empty pattern"},
		{"not toml", "[guard]\ntests = maybe\n", false, nil, "[guard]: cannot read value maybe"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tests, protect, err := ParseGuard(c.text)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil || tests != c.tests || !reflect.DeepEqual(protect, c.protect) {
				t.Fatalf("tests %v, protect %v, err %v", tests, protect, err)
			}
		})
	}
}

// Every file can add to the guard and none can take away: the committed file must not undo the user's own.
func TestLoadGuardOnlyAdds(t *testing.T) {
	cases := []struct {
		name             string
		committed, local string
		tests            bool
		protect          []string
		source           string // which file turned it on
		broken           bool
	}{
		{"neither file", "", "", false, nil, "", false},
		{"committed on", "[guard]\ntests = true\nprotect = \"a/**\"\n", "", true, []string{"a/**"}, File, false},
		{"local on", "", "[guard]\ntests = true\n", true, nil, LocalFile, false},
		{"committed off, local on", "[guard]\ntests = false\n", "[guard]\ntests = true\nprotect = \"b/**\"\n", true, []string{"b/**"}, LocalFile, false},
		{"committed on, local off", "[guard]\ntests = true\nprotect = \"a/**\"\n", "[guard]\ntests = false\nprotect = \"b/**\"\n", true, []string{"a/**", "b/**"}, File, false},
		{"committed broken", "[guard]\ntests = maybe\n", "", true, nil, File, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := repo(t)
			if c.committed != "" {
				write(t, filepath.Join(dir, File), c.committed)
			}
			if c.local != "" {
				write(t, filepath.Join(dir, LocalFile), c.local)
			}
			g := LoadGuard(dir)
			if g.Root != dir || g.Tests != c.tests || !reflect.DeepEqual(g.Protect, c.protect) || (g.Broken != "") != c.broken {
				t.Fatalf("%+v", g)
			}
			if c.source != "" && g.Source != filepath.Join(dir, c.source) {
				t.Fatalf("source %q, want %s", g.Source, c.source)
			}
		})
	}
	if g := LoadGuard(t.TempDir()); g.Root != "" || g.Tests {
		t.Fatalf("outside a project: %+v", g)
	}
}

// A submit reads the same file: [guard] is not an unknown table to it, but a key it does not know is named.
func TestSubmitAcceptsTheGuardTable(t *testing.T) {
	dir := repo(t)
	write(t, filepath.Join(dir, File), "[guard]\ntests = true\nprotect = [\"fixtures/**\"]\ntest = true\n")
	r := model.Request{Cwd: dir, Cmd: "true"}
	a, err := Apply(&r)
	if err != nil || !reflect.DeepEqual(a.Ignored, []string{File + ": guard.test"}) {
		t.Fatalf("ignored %v, err %v", a.Ignored, err)
	}
	write(t, filepath.Join(dir, File), "[guard]\ntests = \"yes\"\n")
	if _, err := Apply(&r); err == nil || !strings.Contains(err.Error(), "guard.tests must be true or false") {
		t.Fatalf("err = %v", err)
	}
}
