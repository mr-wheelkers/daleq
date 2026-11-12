package supervisor

import "testing"

func TestRedirectsOutput(t *testing.T) {
	for cmd, want := range map[string]bool{
		"go test ./... 2>&1":                    false,
		"make >/dev/null 2>&1":                  false,
		"cmd /c build.bat > NUL":                false,
		"echo oops >&2":                         false,
		"go test ./...":                         false,
		"sh -c 'go test ./... > test.log 2>&1'": true,
		"pytest >> out.txt":                     true,
		"godot --headless &> run.log":           true,
		"npm test 2>&1 | tee out.log":           false,
	} {
		if got := RedirectsOutput(cmd); got != want {
			t.Errorf("%q: %v, want %v", cmd, got, want)
		}
	}
}
