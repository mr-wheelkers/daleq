//go:build !windows

package snapshot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// hungFetch puts a git on PATH whose fetch hangs in a child that holds its stderr, as on a share that stopped
// answering. It returns the file that exists once the fetch runs.
func hungFetch(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	script := "#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = fetch ]; then sleep 60 & touch '" + started + "'; wait; exit 1; fi; done\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return started
}

var farSnapshot = &model.Snapshot{Head: "0123456789abcdef0123456789abcdef01234567", Rel: ".", Remote: "/srv/nowhere.git"}

func TestCancelledFetchEndsAndIsNotHeldAgainstTheRemote(t *testing.T) {
	started := hungFetch(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; i < 1000; i++ {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	home, began := t.TempDir(), time.Now()
	_, err := Checkout(ctx, home, "j", farSnapshot, blob.Store{Root: filepath.Join(home, "blobs")}, nil, t.Logf,
		func(string, bool) { t.Error("a cancel was reported as news about the remote") })
	if err == nil || !strings.Contains(err.Error(), "cancelled") || strings.Contains(err.Error(), "access") {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(began); took > 20*time.Second {
		t.Fatalf("took %s", took)
	}
}

func TestFetchOutOfTimeSaysSo(t *testing.T) {
	hungFetch(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	home, told := t.TempDir(), []bool{}
	_, err := Checkout(ctx, home, "j", farSnapshot, blob.Store{Root: filepath.Join(home, "blobs")}, nil, t.Logf,
		func(_ string, ok bool) { told = append(told, ok) })
	if err == nil || !strings.Contains(err.Error(), "timed out after") || strings.Contains(err.Error(), "access") {
		t.Fatalf("err = %v", err)
	}
	if len(told) != 1 || told[0] {
		t.Fatalf("access reports %v, want one failure", told)
	}
}

func TestOnlyARefusalAsksForCredentials(t *testing.T) {
	for msg, want := range map[string]bool{
		"git@github.com: Permission denied (publickey).":                                                                           true,
		"remote: Repository not found.":                                                                                            true,
		"fatal: Authentication failed for 'https://github.com/o/r.git/'":                                                           true,
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled":                                       true,
		"The requested URL returned error: 403":                                                                                    true,
		"fatal: '/srv/nowhere.git' does not appear to be a git repository":                                                         true,
		"ssh: Could not resolve hostname nas: nodename nor servname provided\nPlease make sure you have the correct access rights": false,
		"fatal: unable to create temporary file: No space left on device":                                                          false,
		"error: RPC failed; curl 56 Recv failure: Connection reset by peer":                                                        false,
	} {
		if got := refused(msg); got != want {
			t.Errorf("refused(%q) = %v", msg, got)
		}
	}
}
