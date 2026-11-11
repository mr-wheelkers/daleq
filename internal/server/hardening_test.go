package server

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func idleCoordinator(t *testing.T) *Daemon {
	t.Helper()
	d, err := New(store.Paths{Root: t.TempDir()}, Config{NoLocalNode: true}, func(store.Paths, string) (int, error) {
		t.Fatal("nothing should start")
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func takeOverFrom(t *testing.T, d *Daemon, sha string) store.Paths {
	t.Helper()
	f, err := blob.In(d.Paths.Root).Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	home := store.Paths{Root: t.TempDir()}
	if err := TakeOver(home, f); err != nil {
		t.Fatal(err)
	}
	return home
}

// The state snapshot every node keeps has job environments by name only, and a coordinator rebuilt from it fails
// the queued jobs that had values instead of running them without. The full state of a move keeps them.
func TestPeriodicStateHasEnvNamesOnly(t *testing.T) {
	d := idleCoordinator(t)
	r := model.Request{Cmd: "deploy", Cwd: t.TempDir(), Key: "-", Env: map[string]string{"API_TOKEN": "s3cret-value"}}
	r.Node = "nowhere" // stays queued
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := d.Submit(model.Request{Cmd: "make", Cwd: t.TempDir(), Key: "-", Node: "nowhere"})
	if err != nil {
		t.Fatal(err)
	}

	sha, err := d.buildState(false)
	if err != nil {
		t.Fatal(err)
	}
	home := takeOverFrom(t, d, sha)
	data, err := os.ReadFile(home.JobFile(v.ID))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("s3cret-value")) || !bytes.Contains(data, []byte("API_TOKEN")) {
		t.Fatalf("periodic state record:\n%s", data)
	}
	var j model.Job
	if err := store.ReadJSON(home.JobFile(v.ID), &j); err != nil {
		t.Fatal(err)
	}
	if j.State != model.Failed || !strings.Contains(j.KillReason, "environment") {
		t.Fatalf("queued job with a redacted env: %s %q", j.State, j.KillReason)
	}
	if err := store.ReadJSON(home.JobFile(plain.ID), &j); err != nil || j.State != model.Queued {
		t.Fatalf("a job without env should stay queued: %s %v", j.State, err)
	}

	full, err := d.buildState(true)
	if err != nil {
		t.Fatal(err)
	}
	home = takeOverFrom(t, d, full)
	if err := store.ReadJSON(home.JobFile(v.ID), &j); err != nil || j.State != model.Queued || j.Request.Env["API_TOKEN"] != "s3cret-value" {
		t.Fatalf("full state: %s %v %v", j.State, j.Request.Env, err)
	}
}

// Only the move's target may fetch the full state (it has the CA key), and it is gone once fetched.
func TestMoveStateOnlyForTargetAndDeleted(t *testing.T) {
	d := idleCoordinator(t)
	sha, _, err := blob.In(d.Paths.Root).Put(strings.NewReader("full state"), "")
	if err != nil {
		t.Fatal(err)
	}
	d.move = &moveState{target: "far", advertise: "far:7787", blob: sha}
	if !d.moveBlobFor(sha, "other") || d.moveBlobFor(sha, "far") || d.moveBlobFor(strings.Repeat("0", 64), "other") {
		t.Fatal("move blob access")
	}
	d.blobFetched(sha)
	if blob.In(d.Paths.Root).Has(sha) {
		t.Fatal("the move's state blob is still there")
	}
}

// Job ids from a node name directories: only daleq's own form is taken.
func TestSyncIgnoresMalformedJobIDs(t *testing.T) {
	d := idleCoordinator(t)
	bad := []string{"../../escape", "..", "a/b", `20260101-000000-ab\c`, "20260101-000000-abcd/../x", ""}
	var running []RunningJob
	for _, id := range bad {
		running = append(running, RunningJob{ID: id, StartedAt: time.Now(), Cmd: "x"})
	}
	if err := validSyncIDs(&SyncRequest{Running: running}); err == nil {
		t.Fatal("malformed ids passed the HTTPS check")
	}
	res := d.Sync(SyncRequest{Node: NodeInfo{ID: "n9"}, Running: running,
		Reports: []NodeReport{{ID: "../../escape", Orphaned: true}}})
	if len(res.Held) != 0 || len(d.jobs) != 0 {
		t.Fatalf("adopted %+v", res.Held)
	}
	if _, err := os.Stat(filepath.Join(d.Paths.Root, "escape")); !os.IsNotExist(err) {
		t.Fatal("a directory was made outside the jobs directory")
	}
	good := RunningJob{ID: "20260101-000000-abcd", StartedAt: time.Now()}
	if err := validSyncIDs(&SyncRequest{Running: []RunningJob{good}}); err != nil {
		t.Fatal(err)
	}
}

func TestJoinRateLimit(t *testing.T) {
	var l joinLimiter
	now := time.Now()
	for i := 0; i < int(joinBurst); i++ {
		if !l.allow("10.0.0.1", now) {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if l.allow("10.0.0.1", now) {
		t.Fatal("burst not limited")
	}
	if !l.allow("10.0.0.2", now) {
		t.Fatal("another address was limited")
	}
	if !l.allow("10.0.0.1", now.Add(joinEvery)) {
		t.Fatal("no refill")
	}
}
