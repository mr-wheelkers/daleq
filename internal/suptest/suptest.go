// Package suptest is for tests that run supervisors in their own process. The suites of the daemon, MCP and the CLI
// submit commands written for sh ("echo a; sleep 1"), and a job that names no shell runs under cmd.exe on Windows.
// Run is supervisor.Run, except that on Windows such a job runs under sh, as if it had been submitted with
// --shell sh (Git for Windows' sh): the same tests then run on every OS. What is particular to cmd.exe has tests
// of its own, which name no shell and call supervisor.Run.
package suptest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

// Shell is the shell Run gives a job that names none: "sh" on Windows, "" (the platform's own, sh) elsewhere.
func Shell() string {
	if runtime.GOOS == "windows" {
		return "sh"
	}
	return ""
}

var (
	mu      sync.Mutex
	current testing.TB // the test whose supervisors Run stops when it ends
)

// Attach names the running test, for Run: a supervisor that is still running when the test ends (a job the test
// left behind, such as one its node lost) is cancelled and waited for before the test's temporary folders are
// removed. Without that the removal fails on Windows, where an open output.log cannot be deleted. Call it before
// the daemon starts; the tests of a package run one at a time.
func Attach(t testing.TB) {
	mu.Lock()
	current = t
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		if current == t {
			current = nil
		}
		mu.Unlock()
	})
}

// Run runs job id's supervisor to the end, like supervisor.Run.
func Run(paths store.Paths, id string, opt supervisor.Options) error {
	if sh := Shell(); sh != "" {
		route(paths.Spec(id), sh)
	}
	done := make(chan struct{})
	defer close(done)
	mu.Lock()
	t := current
	mu.Unlock()
	if t != nil {
		// Registered after the folders this job lives in were made, so it runs before they are removed.
		t.Cleanup(func() {
			select {
			case <-done:
				return
			default:
			}
			_ = os.WriteFile(paths.Cancel(id), nil, 0o600)
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Errorf("the supervisor of %s was still running 15s after the test ended", id)
			}
		})
	}
	return supervisor.Run(paths, id, opt)
}

// route names sh in a spec that has a command and no shell. Every other field stays as the daemon wrote it. A
// spec that cannot be read is left for the supervisor to report.
func route(path, sh string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var spec map[string]json.RawMessage
	if json.Unmarshal(data, &spec) != nil {
		return
	}
	if _, named := spec["shell"]; named {
		return
	}
	if _, plugin := spec["plugin"]; plugin {
		return
	}
	spec["shell"] = json.RawMessage(`"` + sh + `"`)
	_ = store.WriteJSON(path, spec)
}

// Path is path as a command for sh takes it: with forward slashes on Windows, where sh reads a backslash as an
// escape.
func Path(path string) string { return filepath.ToSlash(path) }

var shVar = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)`)

// HostEcho is a command that appends text as a line to file, for what always runs under the platform's own shell
// whatever the job's is: notify and a shell pool's heal (cmd.exe on Windows). Variables are written as in sh
// ($DALEQ_ID) and become %DALEQ_ID% for cmd.exe, whose lines end in \r\n.
func HostEcho(text, file string) string {
	if runtime.GOOS == "windows" {
		return "echo " + shVar.ReplaceAllString(text, "%$1%") + `>> "` + file + `"`
	}
	return `echo "` + text + `" >> ` + file
}
