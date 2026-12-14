package server

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// unreachable is a coordinator that is down.
type unreachable struct{ direct }

func (unreachable) Sync(SyncRequest) (SyncResponse, error) {
	return SyncResponse{}, errors.New("host is down")
}

// oldBlob stores a blob last used age ago.
func oldBlob(t *testing.T, p store.Paths, content string, age time.Duration) string {
	t.Helper()
	sha, _, err := blob.In(p.Root).Put(strings.NewReader(content), "")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(blob.In(p.Root).Path(sha), at, at); err != nil {
		t.Fatal(err)
	}
	return sha
}

// oldJob leaves a job that finished age ago in a node's home.
func oldJob(t *testing.T, p store.Paths, id string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := store.WriteJSON(p.Status(id), model.Status{State: model.Succeeded, FinishedAt: &at}); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

const day = 24 * time.Hour

func TestOwnHomeNodePrunesStoredBlobs(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	a := ownHomeNode(t, d, "far")
	st := blob.In(a.Paths.Root)
	old, fresh := oldBlob(t, a.Paths, "old", 8*day), oldBlob(t, a.Paths, "fresh", 6*day)
	needed := oldBlob(t, a.Paths, "needed", 8*day)
	a.worktrees = map[string]*model.Snapshot{"j": {Bundle: needed}}
	a.preparing = map[string]bool{"j": true}
	a.lastPrune = time.Time{}
	a.SyncOnce()
	if st.Has(old) {
		t.Error("a blob unused for longer than retain_days is still there")
	}
	if !st.Has(fresh) || !st.Has(needed) {
		t.Errorf("removed a recent blob (%v) or one a job being prepared needs (%v)", !st.Has(fresh), !st.Has(needed))
	}
}

// A blob stored again, or used again, counts as fresh.
func TestStoringABlobAgainKeepsIt(t *testing.T) {
	p := store.Paths{Root: t.TempDir()}
	sha := oldBlob(t, p, "again", 8*day)
	if _, _, err := blob.In(p.Root).Put(strings.NewReader("again"), ""); err != nil {
		t.Fatal(err)
	}
	if blob.In(p.Root).GC(nil, 7*day); !blob.In(p.Root).Has(sha) {
		t.Fatal("removed a blob that was just stored again")
	}
}

func TestNodePrunesWhileTheCoordinatorIsDown(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	a := ownHomeNode(t, d, "far")
	oldJob(t, a.Paths, "gone", 8*day)
	oldJob(t, a.Paths, "unsent", 8*day)
	old := oldBlob(t, a.Paths, "old", 8*day)
	a.held = []Held{{ID: "unsent"}}
	a.saveHeld()

	// The node restarts while the coordinator is down: it knows what it held only from its home.
	b := &NodeAgent{Paths: a.Paths, Info: NodeInfo{ID: "far", OS: "test", Arch: "x"}, Launch: inProcess, Coord: unreachable{direct{d}}}
	b.SyncOnce()
	if exists(a.Paths.JobDir("gone")) || blob.In(a.Paths.Root).Has(old) {
		t.Error("nothing was pruned without the coordinator")
	}
	if !exists(a.Paths.JobDir("unsent")) {
		t.Error("pruned a job whose outcome the coordinator may not have")
	}
}

// Without a record of what it held (a home from an older daleq), a node cut off from its coordinator keeps all.
func TestNodeWithoutARecordPrunesNothingOffline(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	p := store.Paths{Root: t.TempDir()}
	oldJob(t, p, "maybe-unsent", 8*day)
	b := &NodeAgent{Paths: p, Info: NodeInfo{ID: "far", OS: "test", Arch: "x"}, Launch: inProcess, Coord: unreachable{direct{d}}}
	b.SyncOnce()
	if !exists(p.JobDir("maybe-unsent")) {
		t.Error("pruned a job it cannot know the coordinator has")
	}
}
