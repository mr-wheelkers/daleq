// Package blob is daleq's content-addressed file store: snapshot patches and bundles today, pipeline outputs
// next. A blob is named by the SHA-256 of its bytes and stored once, at <home>/blobs/ab/<sha>, written to a temp
// file and renamed so a reader never sees half of one.
package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Store is a blob directory.
type Store struct{ Root string }

// In is the blob store of a daleq home.
func In(home string) Store { return Store{Root: filepath.Join(home, "blobs")} }

var shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Valid reports whether s looks like a blob name.
func Valid(s string) bool { return shaRE.MatchString(s) }

// Path is where a blob lives.
func (s Store) Path(sha string) string { return filepath.Join(s.Root, sha[:2], sha) }

// Has reports whether the store holds a blob.
func (s Store) Has(sha string) bool {
	if !Valid(sha) {
		return false
	}
	_, err := os.Stat(s.Path(sha))
	return err == nil
}

// ErrMismatch means the bytes did not hash to the name they were sent under.
var ErrMismatch = errors.New("blob content does not match its sha256")

// Put stores r. When want is set, the content must hash to it. It returns the sha and the size.
func (s Store) Put(r io.Reader, want string) (string, int64, error) {
	if want != "" && !Valid(want) {
		return "", 0, fmt.Errorf("bad blob name %q", want)
	}
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(s.Root, ".put-*")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if want != "" && sha != want {
		return "", 0, ErrMismatch
	}
	dst := s.Path(sha)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", 0, err
	}
	if _, err := os.Stat(dst); err == nil {
		s.Touch(sha)
		return sha, n, nil // already here
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", 0, err
	}
	return sha, n, nil
}

// Touch marks a blob as used now, which is the age GC goes by.
func (s Store) Touch(sha string) {
	if Valid(sha) {
		now := time.Now()
		_ = os.Chtimes(s.Path(sha), now, now)
	}
}

// PutFile stores a file.
func (s Store) PutFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return s.Put(f, "")
}

// Open opens a blob for reading.
func (s Store) Open(sha string) (*os.File, error) {
	if !Valid(sha) {
		return nil, fmt.Errorf("bad blob name %q", sha)
	}
	return os.Open(s.Path(sha))
}

// GC removes blobs not in keep that are older than minAge (so a blob uploaded for a job still being submitted
// is never collected), and returns how many it removed.
func (s Store) GC(keep map[string]bool, minAge time.Duration) int {
	removed := 0
	cutoff := time.Now().Add(-minAge)
	_ = filepath.WalkDir(s.Root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil // no store yet, or a file that went away meanwhile: e may be nil
		}
		// Temporary files (.put-*, .out-*, .state-*) are left only by a transfer or a daemon that died midway.
		temp := strings.HasPrefix(e.Name(), ".put-") || strings.HasPrefix(e.Name(), ".out-") || strings.HasPrefix(e.Name(), ".state-")
		if e.IsDir() || (!Valid(e.Name()) && !temp) || keep[e.Name()] {
			return nil
		}
		before := cutoff
		if temp && minAge < time.Hour {
			before = time.Now().Add(-time.Hour) // never one a transfer may still be writing
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().Before(before) {
			if os.Remove(path) == nil {
				removed++
			}
		}
		return nil
	})
	return removed
}
