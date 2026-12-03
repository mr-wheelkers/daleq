package main

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// With DALEQ_TEST_ARGV=1 the test binary is a program that prints its arguments as JSON: the end-to-end tests
// run it through each shell to see which arguments arrive.
func TestMain(m *testing.M) {
	if os.Getenv("DALEQ_TEST_ARGV") == "1" {
		json.NewEncoder(os.Stdout).Encode(os.Args[1:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const injection = `x" & echo INJECTED & rem "`

func TestQuoteForEachShell(t *testing.T) {
	for _, c := range []struct {
		shell string
		args  []string
		want  string // "" = refused
	}{
		{"sh", []string{"echo", "-n", "hi"}, "echo -n hi"},
		{"sh", []string{"go", "test", "./...", "-run=TestX"}, "go test ./... -run=TestX"},
		{"sh", []string{"grep", "a b", "f"}, "grep 'a b' f"},
		{"sh", []string{"echo", injection}, `echo 'x" & echo INJECTED & rem "'`},
		{"sh", []string{"echo", "$(id)", "`id`", "%PATH%", "it's"}, `echo '$(id)' '` + "`id`" + `' %PATH% 'it'\''s'`},
		{"bash", []string{"printf", "a\nb", ""}, "printf 'a\nb' ''"},
		{"sh", []string{"sh", "-c", `printf "[%s]\n" "$@"`, "x"}, `sh -c 'printf "[%s]\n" "$@"' x`},
		{"powershell", []string{"echo", injection}, `echo 'x" & echo INJECTED & rem "'`},
		{"pwsh", []string{"echo", "$(id)", "`id`", "%PATH%", "it's", ""}, "echo '$(id)' '`id`' '%PATH%' 'it''s' ''"},
		{"pwsh", []string{"echo", "a’b", "a,b", "@x"}, "echo 'a’’b' 'a,b' '@x'"},
		{"powershell", []string{`C:\Program Files\x.exe`, "-v"}, `& 'C:\Program Files\x.exe' -v`},
		{"powershell", []string{`C:\x.exe`, "a\nb"}, "C:\\x.exe 'a\nb'"},
		{"cmd", []string{"echo", "a & b", "x|y", "<>^()", ""}, `echo "a & b" "x|y" "<>^()" ""`},
		{"cmd", []string{`C:\Program Files\x.exe`, `C:\a dir\`, `C:\b`}, `"C:\Program Files\x.exe" "C:\a dir\\" C:\b`},
		{"cmd", []string{"echo", "$(id)", "`id`"}, "echo \"$(id)\" \"`id`\""},
		{"cmd", []string{"echo", injection}, ""},
		{"cmd", []string{"echo", "%PATH%"}, ""},
		{"cmd", []string{"echo", "hi!"}, ""},
		{"cmd", []string{"echo", "a\nb"}, ""},
		{"cmd", []string{"echo", "a\rb"}, ""},
	} {
		got, err := quoteFor(c.shell, c.args)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s %q = %s, want refused", c.shell, c.args, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s %q = %s, %v; want %s", c.shell, c.args, got, err, c.want)
		}
	}
}

func TestCommandForPicksTheTargetShell(t *testing.T) {
	native := "sh"
	if runtime.GOOS == "windows" {
		native = "cmd"
	}
	for _, c := range []struct {
		args              []string
		shell, goos, node string
		want, pin         string
		refused           bool
	}{
		{args: []string{"make test | tail -30"}, want: "make test | tail -30"},                  // one argument: as written
		{args: []string{"x\" & echo hi"}, want: "x\" & echo hi"},                                // also when cmd would not take it quoted
		{args: []string{"go", "test", "./...", "-run=TestX"}, want: "go test ./... -run=TestX"}, // plain everywhere: no pin
		{args: []string{"grep", "a b", "f"}, shell: "bash", want: "grep 'a b' f"},
		{args: []string{"grep", "a b", "f"}, shell: "pwsh", want: "grep 'a b' f"},
		{args: []string{"grep", "a b", "f"}, goos: "linux", want: "grep 'a b' f"},
		{args: []string{"grep", "a b", "f"}, goos: "windows", want: `grep "a b" f`},
		{args: []string{"grep", "a b", "f"}, node: "mac", refused: true},
		{args: []string{"grep", "a b", "f"}, shell: "sh", node: "mac", want: "grep 'a b' f"},
		{args: []string{"echo", injection}, shell: "cmd", refused: true},
		{args: []string{"echo", injection}, goos: "windows", refused: true},
		{args: []string{"echo", injection}, shell: "bash", want: `echo 'x" & echo INJECTED & rem "'`},
	} {
		got, pin, err := commandFor(c.args, c.shell, c.goos, c.node)
		if c.refused {
			if err == nil {
				t.Errorf("%q shell=%q os=%q node=%q = %s, want refused", c.args, c.shell, c.goos, c.node, got)
			}
			continue
		}
		if err != nil || got != c.want || pin != c.pin {
			t.Errorf("%q shell=%q os=%q node=%q = %s pin %q, %v; want %s pin %q", c.args, c.shell, c.goos, c.node, got, pin, err, c.want, c.pin)
		}
	}
	// Needing quotes, with nothing saying where the job runs: the client's shell, and the job pinned to it.
	got, pin, err := commandFor([]string{"grep", "a b", "f"}, "", "", "")
	want, _ := quoteFor(native, []string{"grep", "a b", "f"})
	if err != nil || got != want || pin != native {
		t.Errorf("unpinned = %s pin %q, %v; want %s pin %q", got, pin, err, want, native)
	}
}

// TestQuotedArgumentsArriveAsTyped runs the quoted command lines through each shell installed here, exactly as a
// job runs them (proc.ShellNamed), and checks that each argument reaches the program unchanged and that nothing
// in it runs as a command.
func TestQuotedArgumentsArriveAsTyped(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DALEQ_TEST_ARGV", "1")
	t.Setenv("INJECTED", "INJECTED")
	hostile := []string{
		injection,
		`x' ; echo INJECTED ; echo '`,
		"x’; echo INJECTED; ’",
		"$(echo INJECTED)",
		"`echo INJECTED`",
		"%INJECTED%", "!INJECTED!", "$INJECTED", "${INJECTED}", "$env:INJECTED",
		"a & echo INJECTED", "a | echo INJECTED", "a ; echo INJECTED", "a && echo INJECTED",
		"a\necho INJECTED", "a\r\necho INJECTED",
		"<>^()&|", "it's", "@x", "a,b", "a b", "",
		`C:\a dir\`,
	}
	shells := []string{"sh", "bash", "pwsh"}
	if runtime.GOOS == "windows" {
		shells = []string{"cmd", "powershell", "pwsh", "bash", "sh"}
	}
	for _, sh := range shells {
		if sh != "cmd" && proc.Resolve(sh) == "" {
			t.Logf("%s: not installed, skipped", sh)
			continue
		}
		for _, a := range hostile {
			line, err := quoteFor(sh, []string{self, a})
			if err != nil {
				if sh != "cmd" || !strings.ContainsAny(a, "\"%!\r\n") {
					t.Errorf("%s refused %q: %v", sh, a, err)
				}
				continue
			}
			c, err := proc.ShellNamed(sh, line, true)
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.CombinedOutput()
			if err != nil {
				t.Errorf("%s %s: %v\n%s", sh, line, err, out)
				continue
			}
			var got []string
			for _, l := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
				if strings.TrimSpace(l) == "INJECTED" {
					t.Errorf("%s ran a command from the argument %q: %s\n%s", sh, a, line, out)
				}
				if strings.HasPrefix(l, "[") && got == nil {
					json.Unmarshal([]byte(l), &got)
				}
			}
			// Some arguments reach the program changed by the shell itself, not by the quoting; nothing may run,
			// though. Windows PowerShell 5.1 (and pwsh in legacy mode) pass a " inside an argument, an empty
			// argument, a line break and a trailing \ mangled; Git Bash drops the \r of a \r\n in its script.
			if runtime.GOOS == "windows" {
				if (sh == "powershell" || sh == "pwsh") && (a == "" || strings.ContainsAny(a, "\"\r\n") || strings.HasSuffix(a, `\`)) {
					continue
				}
				if (sh == "bash" || sh == "sh") && strings.Contains(a, "\r") {
					continue
				}
			}
			if len(got) != 1 || got[0] != a {
				t.Errorf("%s: %q arrived as %q (line %s)\n%s", sh, a, got, line, out)
			}
		}
	}
}

// A refused argument stops the submit before anything reaches the daemon (the client here could not reach one).
func TestSubmitRefusesWhatCmdCannotTake(t *testing.T) {
	t.Setenv("DALEQ_HOME", t.TempDir())
	var out, errb strings.Builder
	code, err := submit(client.Client{}, []string{"--shell", "cmd", "--", "echo", injection}, &out, &errb)
	if code != 64 || err == nil || !strings.Contains(err.Error(), "cmd.exe") {
		t.Fatalf("submit = %d, %v", code, err)
	}
	code, err = submit(client.Client{}, []string{"--node", "mac", "--", "grep", "a b", "f"}, &out, &errb)
	if code != 64 || err == nil || !strings.Contains(err.Error(), "--shell") {
		t.Fatalf("submit --node = %d, %v", code, err)
	}
}
