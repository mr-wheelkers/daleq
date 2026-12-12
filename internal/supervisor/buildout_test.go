package supervisor

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/buildout"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// What a job builds outside its checkout is removed once it is over the limits, also when the job failed.
func TestBuildOutputOfAJobIsCleanedUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh")
	}
	target := filepath.Join(t.TempDir(), "target")
	p := store.Paths{Root: t.TempDir()}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Cmd: `export CARGO_TARGET_DIR=` + target + `; mkdir -p "$CARGO_TARGET_DIR/debug" "$CARGO_TARGET_DIR/out" &&
touch "$CARGO_TARGET_DIR/debug/.cargo-lock" "$CARGO_TARGET_DIR/out/result" && echo obj > "$CARGO_TARGET_DIR/debug/a.o"; exit 1`,
		Cwd: t.TempDir(), TimeoutSec: 30}
	if err := store.WriteJSON(p.Spec("j"), spec); err != nil {
		t.Fatal(err)
	}
	if err := Run(p, "j", fast()); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := p.ReadStatus("j"); st.State != model.Failed {
		t.Fatalf("%+v", st)
	}
	time.Sleep(10 * time.Millisecond)
	if got := buildout.Clean(p, buildout.Limits{MaxAge: time.Millisecond}, t.Logf); len(got) != 1 {
		t.Errorf("removed %v", got)
	}
	if _, err := os.Stat(filepath.Join(target, "debug")); err == nil {
		t.Error("the build output is still there")
	}
	if _, err := os.Stat(filepath.Join(target, "out", "result")); err != nil {
		t.Error("a result is gone:", err)
	}
}
