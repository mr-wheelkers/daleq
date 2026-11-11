package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// MaxSocketPath is the longest socket path daleq uses as is. sun_path holds 104 bytes on macOS and 108 on Linux,
// NUL included; anything longer fails with a bare "invalid argument".
const MaxSocketPath = 100

// Socket is $DALEQ_SOCKET, else daleq.sock in the root (unix sockets work on Windows 10+ too). When that path is
// too long for a unix socket (a deep DALEQ_HOME), it is a per-home socket in a private short directory instead;
// see ShortSocketDir.
func (p Paths) Socket() string {
	if s := os.Getenv("DALEQ_SOCKET"); s != "" {
		return s
	}
	if s := filepath.Join(p.Root, "daleq.sock"); len(s) <= MaxSocketPath {
		return s
	}
	root, err := filepath.Abs(p.Root)
	if err != nil {
		root = p.Root
	}
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(ShortSocketDir(), hex.EncodeToString(sum[:6])+".sock")
}

// SocketIsFallback reports whether Socket is the short fallback rather than the one in the root.
func (p Paths) SocketIsFallback() bool {
	return os.Getenv("DALEQ_SOCKET") == "" && filepath.Dir(p.Socket()) == ShortSocketDir()
}

// PrepareSocket makes sure the directory of the socket exists. The short fallback directory is shared ground
// (/tmp), so it must be a real directory owned by this user and closed to others; otherwise someone else could
// stand in for the daemon.
func (p Paths) PrepareSocket() error {
	if !p.SocketIsFallback() {
		return nil
	}
	dir := ShortSocketDir()
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	if err := checkPrivateDir(dir); err != nil {
		return fmt.Errorf("socket directory %s: %w (remove it, or set DALEQ_SOCKET)", dir, err)
	}
	return restrictToOwner(dir)
}

// CheckSocket is what a client checks before it connects: when the socket is the short fallback, its directory
// must be a real directory owned by this user and closed to others, as PrepareSocket left it. Otherwise another
// local user could have made it and be listening there, receiving our commands and their environments and
// answering with made-up results. A missing directory is fine: then there is no socket to connect to, and the
// daemon makes the directory when it starts.
func (p Paths) CheckSocket() error {
	if !p.SocketIsFallback() {
		return nil
	}
	dir := ShortSocketDir()
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	if err := checkPrivateDir(dir); err != nil {
		return fmt.Errorf("refusing to connect to %s: socket directory %s: %v; another user could be listening "+
			"there (remove the directory if it is not yours, or set DALEQ_SOCKET, or use a shorter DALEQ_HOME)",
			p.Socket(), dir, err)
	}
	return nil
}
