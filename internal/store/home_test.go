package store

import (
	"errors"
	"strings"
	"testing"
)

func TestChooseWindowsRoot(t *testing.T) {
	const newRoot, legacy = `C:\Users\me\.daleq`, `C:\Users\me\AppData\Local\daleq`
	cases := []struct {
		name        string
		present     []string
		virtualized bool
		want        string
	}{
		{"fresh install", nil, false, newRoot},
		{"new home exists", []string{newRoot, legacy + `\home.id`}, false, newRoot},
		{"old home in use", []string{legacy + `\home.id`}, false, legacy},
		{"old home with jobs only", []string{legacy + `\jobs`}, false, legacy},
		{"old home only a packaged app's copy", []string{legacy + `\home.id`}, true, newRoot},
		{"old folder holds only a service launcher", []string{legacy + `\daleq-service.cmd`}, false, newRoot},
	}
	for _, c := range cases {
		exists := func(p string) bool {
			for _, q := range c.present {
				if p == q || strings.HasPrefix(q, p+`\`) {
					return true
				}
			}
			return false
		}
		virtualized := func(string) bool { return c.virtualized }
		// filepath.Join on unix keeps the backslashes in the fixtures: join the way the code does.
		if got := chooseWindowsRoot(newRoot, legacy, func(p string) bool { return exists(strings.ReplaceAll(p, "/", `\`)) }, virtualized); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestPackageOf(t *testing.T) {
	for final, want := range map[string]string{
		`C:\Users\me\AppData\Local\Packages\Claude_pzs8sxrjxfjjc\LocalCache\Local\daleq`:     "Claude_pzs8sxrjxfjjc",
		`C:\Users\me\appdata\local\packages\Claude_pzs8sxrjxfjjc\LocalCache\Roaming\daleq\x`: "Claude_pzs8sxrjxfjjc",
		`\Device\HarddiskVolume3\Users\me\AppData\Local\Packages\P_1\LocalCache\Local\daleq`: "P_1",
		`C:\Users\me\AppData\Local\daleq`:                                    "",
		`C:\Users\me\AppData\Local\Packages\Claude_pzs8sxrjxfjjc\LocalState`: "",
		`C:\Users\me\AppData\Local\Packages`:                                 "",
		`E:\daleq-home`:                                                      "",
	} {
		got, ok := packageOf(final)
		if got != want || ok != (want != "") {
			t.Errorf("packageOf(%s) = %q, %v; want %q", final, got, ok, want)
		}
	}
}

func TestUnderDir(t *testing.T) {
	for _, c := range []struct {
		path, dir string
		want      bool
	}{
		{`C:\Users\me\AppData\Local\daleq\daleq.sock`, `C:\Users\me\AppData`, true},
		{`c:\users\ME\appdata\local\daleq\daleq.sock`, `C:\Users\me\AppData`, true},
		{`C:\Users\me\AppData`, `C:\Users\me\AppData\`, true},
		{`C:\Users\me\AppDataX\daleq.sock`, `C:\Users\me\AppData`, false},
		{`C:\Users\me\.daleq\daleq.sock`, `C:\Users\me\AppData`, false},
		{`C:\x`, ``, false},
	} {
		if got := underDir(c.path, c.dir); got != c.want {
			t.Errorf("underDir(%s, %s) = %v", c.path, c.dir, got)
		}
	}
}

// Nothing to explain about a socket error on an ordinary home: the error comes back as it was.
func TestExplainSocketErrorPassesOrdinaryErrors(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", "")
	p := Paths{Root: t.TempDir()}
	err := errors.New("connection refused")
	if got := p.ExplainSocketError(err); got != err {
		t.Fatal(got)
	}
	if p.SocketTrouble() != "" {
		t.Fatal(p.SocketTrouble())
	}
	if p.ExplainSocketError(nil) != nil {
		t.Fatal("nil error explained")
	}
}
