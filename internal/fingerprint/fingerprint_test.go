package fingerprint

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfCommandSeesIgnoredInputsItNames(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".pilot/\n"), 0o644)
	os.Mkdir(filepath.Join(dir, ".pilot"), 0o755)
	scenario := filepath.Join(dir, ".pilot", "s05.json")
	os.WriteFile(scenario, []byte(`{"seed": 7}`), 0o644)
	other := filepath.Join(dir, ".pilot", "other.json")
	os.WriteFile(other, []byte("a"), 0o644)

	cmd := "pilot scenario replay .pilot/s05.json --config=.pilot/other.json 2>&1 | tail"
	if got := NamedFiles(dir, cmd, nil); len(got) != 2 || got[0] != scenario || got[1] != other {
		t.Fatalf("NamedFiles = %q", got)
	}
	// What the command writes is not an input: redirect targets, -o/--out values, declared outputs.
	for _, c := range []string{"cat x > .pilot/s05.json", "gen 2>.pilot/s05.json", "go build -o .pilot/s05.json", "tool --out=.pilot/s05.json", "make .pilot/s05.json"} {
		var outputs []string
		if strings.HasPrefix(c, "make") {
			outputs = []string{".pilot/s05.json"}
		}
		if got := NamedFiles(dir, c, outputs); len(got) != 0 {
			t.Errorf("NamedFiles(%q) = %q, want none", c, got)
		}
	}
	tree, before := Of(dir), OfCommand(dir, cmd, nil)
	if before == "" || before == tree {
		t.Fatalf("OfCommand %q should differ from the tree's %q when the command names files", before, tree)
	}
	os.WriteFile(scenario, []byte(`{"seed": 9}`), 0o644) // ignored, so the tree's fingerprint stays the same
	if Of(dir) != tree {
		t.Fatal("an ignored file changed the tree fingerprint")
	}
	if after := OfCommand(dir, cmd, nil); after == before {
		t.Fatal("editing an ignored input the command names must change its fingerprint")
	}
	if OfCommand(dir, "go test ./...", nil) != tree {
		t.Fatal("a command naming no files has the tree's fingerprint")
	}
}
