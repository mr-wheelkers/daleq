package proc

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every process daleq starts must be windowless on Windows: the daemon and supervisors have no console, so a
// console program they start without CREATE_NO_WINDOW opens a visible window. One daemon start used to open about
// ten (its capability probe); with several daemons starting at once, the windows exhausted the machine's memory.
//
// So every exec.Command outside this package is either wrapped in Hidden, or marked on its line as hidden another
// way: "hidden by NewGroup" (job and plugin commands), "detached" (proc.Detach), or "unix only" / "darwin only".
func TestEveryHelperProcessIsWindowless(t *testing.T) {
	root := filepath.Join("..", "..")
	var bad []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == ".claude" || n == "testdata" || n == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		slash := filepath.ToSlash(path)
		if strings.Contains(slash, "/internal/proc/") || strings.HasSuffix(slash, "_darwin.go") || strings.HasSuffix(slash, "_unix.go") {
			return nil // this package builds job commands (hidden by NewGroup); unix files can't open windows
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if !strings.Contains(line, "exec.Command(") && !strings.Contains(line, "exec.CommandContext(") {
				continue
			}
			if strings.Contains(line, "Hidden(exec.Command") {
				continue
			}
			ok := false
			for _, mark := range []string{"hidden by NewGroup", "detached", "unix only", "darwin only"} {
				if strings.Contains(line, mark) {
					ok = true
				}
			}
			if !ok && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				bad = append(bad, slash+":"+itoa(n)+": "+strings.TrimSpace(line))
			}
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Fatalf("processes started without proc.Hidden (each opens a console window on Windows when daleq has no console):\n  %s",
			strings.Join(bad, "\n  "))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
