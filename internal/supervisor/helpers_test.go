package supervisor

import (
	"os"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func fast() Options {
	return Options{Tick: 50 * time.Millisecond, KillGrace: 500 * time.Millisecond, StatusEvery: 100 * time.Millisecond, DrainTimeout: time.Second}
}

func run(t *testing.T, spec Spec, during func(p store.Paths)) (model.Status, string, time.Duration) {
	t.Helper()
	p := store.Paths{Root: t.TempDir()}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	if spec.Cwd == "" {
		spec.Cwd = t.TempDir()
	}
	if spec.TimeoutSec == 0 {
		spec.TimeoutSec = 30
	}
	if err := store.WriteJSON(p.Spec("j"), spec); err != nil {
		t.Fatal(err)
	}
	if during != nil {
		go during(p)
	}
	start := time.Now()
	if err := Run(p, "j", fast()); err != nil {
		t.Fatal(err)
	}
	st, ok, err := p.ReadStatus("j")
	if !ok || err != nil {
		t.Fatalf("no status: %v", err)
	}
	log, _ := os.ReadFile(p.Log("j"))
	return st, string(log), time.Since(start)
}
