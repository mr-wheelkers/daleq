//go:build !windows

package client

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// A long DALEQ_HOME puts the socket in a short shared directory. If that directory is open to other users, one of
// them could be listening there in the daemon's place: the client must refuse rather than send it anything.
func TestClientRefusesOpenFallbackSocketDir(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", "")
	// A short directory: t.TempDir() is under /var/folders/… on macOS, too long for a socket path, so the
	// fallback would rightly skip XDG_RUNTIME_DIR.
	runtime, err := os.MkdirTemp("/tmp", "dq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtime) })
	if err := os.Chmod(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	p := store.Paths{Root: filepath.Join(t.TempDir(), strings.Repeat("deep/", 25))}
	if !p.SocketIsFallback() || filepath.Dir(p.Socket()) != filepath.Join(runtime, "daleq") {
		t.Fatalf("expected the fallback socket under XDG_RUNTIME_DIR, got %s", p.Socket())
	}
	dir := filepath.Dir(p.Socket())
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil { // as if someone else had made it, open to all
		t.Fatal(err)
	}
	l, err := net.Listen("unix", p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			got <- struct{}{}
			c.Close()
		}
	}()
	_, err = Client{Paths: p}.Call(server.Request{Op: server.OpPing})
	if err == nil || !strings.Contains(err.Error(), "refusing to connect") || !strings.Contains(err.Error(), "open to other users") {
		t.Fatalf("want a refusal, got %v", err)
	}
	select {
	case <-got:
		t.Fatal("the client connected to the impostor's socket")
	case <-time.After(200 * time.Millisecond):
	}

	// Once the directory is private again, the client connects.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckSocket(); err != nil {
		t.Fatal(err)
	}
}

// When the per-user service serves this home, a call that finds no daemon starts it through the service (on
// macOS, launchd: a daemon this process spawned would be the calling app's for Local Network access, and lose
// the network when that app's process ends) rather than spawning one of its own.
func TestAutoStartUsesTheService(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("DALEQ_SOCKET", filepath.Join(dir, "d.sock"))
	p := store.Paths{Root: t.TempDir()}
	var asked string
	old := startService
	t.Cleanup(func() { startService = old })
	startService = func(root string) bool {
		asked = root
		l, err := net.Listen("unix", p.Socket())
		if err != nil {
			t.Error(err)
			return false
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, 4096)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte(`{"ok":true}` + "\n"))
				c.Close()
			}
		}()
		return true
	}
	if _, err := (Client{Paths: p, AutoStart: true}).Call(server.Request{Op: server.OpPing}); err != nil {
		t.Fatal(err)
	}
	if asked != p.Root {
		t.Fatalf("the service was asked for %q, want %q", asked, p.Root)
	}
}
