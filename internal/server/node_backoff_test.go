package server

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// flakyCoord is a coordinator the test can take away and bring back; it counts the syncs that reached it.
type flakyCoord struct {
	direct
	mu    sync.Mutex
	down  bool
	calls int
}

func (f *flakyCoord) Sync(req SyncRequest) (SyncResponse, error) {
	f.mu.Lock()
	f.calls++
	down := f.down
	f.mu.Unlock()
	if down {
		return SyncResponse{}, errors.New("dial tcp: connect: no route to host")
	}
	return f.direct.Sync(req)
}

func (f *flakyCoord) set(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down, f.calls = down, 0
}

func (f *flakyCoord) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// A node whose coordinator is unreachable backs off between tries, up to SyncBackoffMax, instead of retrying at
// its poll rate (twice a second by default, thousands of log lines an hour); once the coordinator answers again
// it syncs at its poll rate again.
func TestNodeBacksOffWhileSyncsFailAndRecovers(t *testing.T) {
	old := SyncBackoffMax
	SyncBackoffMax = 80 * time.Millisecond
	t.Cleanup(func() { SyncBackoffMax = old })

	d, a := coordinatorOnly(t, Config{})
	f := &flakyCoord{direct: direct{d}, down: true}
	a.Coord = f
	a.Every = 10 * time.Millisecond
	stop := make(chan struct{})
	defer close(stop)
	go a.Run(stop)

	// Pauses 10, 20, 40, 80, 80, ... ms: about 8 tries in 500ms, where the poll rate alone makes about 50.
	time.Sleep(500 * time.Millisecond)
	if n := f.count(); n > 12 {
		t.Fatalf("%d syncs in 500ms while the coordinator was unreachable: no backoff", n)
	} else if n < 4 {
		t.Fatalf("%d syncs in 500ms: backed off past SyncBackoffMax", n)
	}

	f.set(false)
	// The next try comes within SyncBackoffMax; after it succeeds the node is back at its poll rate.
	time.Sleep(SyncBackoffMax + 20*time.Millisecond)
	f.set(false)
	time.Sleep(200 * time.Millisecond)
	if n := f.count(); n < 10 {
		t.Fatalf("%d syncs in 200ms after the coordinator came back: still backing off", n)
	}
}

func TestSyncPause(t *testing.T) {
	max := 10 * time.Second
	for _, c := range []struct {
		every    time.Duration
		failures int
		want     time.Duration
	}{
		{500 * time.Millisecond, 0, 500 * time.Millisecond},
		{500 * time.Millisecond, 1, 500 * time.Millisecond},
		{500 * time.Millisecond, 2, time.Second},
		{500 * time.Millisecond, 4, 4 * time.Second},
		{500 * time.Millisecond, 6, max},
		{500 * time.Millisecond, 1000, max},
		{30 * time.Second, 3, 30 * time.Second}, // a poll slower than the cap is never made faster
	} {
		if got := syncPause(c.every, c.failures, max); got != c.want {
			t.Errorf("syncPause(%s, %d) = %s, want %s", c.every, c.failures, got, c.want)
		}
	}
}
