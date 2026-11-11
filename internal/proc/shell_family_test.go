package proc

import (
	"runtime"
	"testing"
)

func TestSyntaxFamily(t *testing.T) {
	own := "sh"
	if runtime.GOOS == "windows" {
		own = "cmd"
	}
	for cmd, want := range map[string]string{
		"go test ./...":               "",
		"python3 --version":           "",
		"make -j8 build/out.bin":      "",
		"python3 --version; uname -s": own,
		"echo a && echo b":            own,
		"echo $HOME":                  own,
		"echo %PATH%":                 own,
		`go test -run "A|B" ./...`:    own,
		"ls > out.txt":                own,
	} {
		if got := SyntaxFamily(cmd); got != want {
			t.Errorf("%q: %q, want %q", cmd, got, want)
		}
	}
}
