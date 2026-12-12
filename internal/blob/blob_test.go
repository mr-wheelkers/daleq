package blob

import (
	"strings"
	"testing"
	"time"
)

func TestPutOpenGC(t *testing.T) {
	s := Store{Root: t.TempDir()}
	sha, n, err := s.Put(strings.NewReader("hello"), "")
	if err != nil || n != 5 || !s.Has(sha) {
		t.Fatalf("%s %d %v", sha, n, err)
	}
	if _, _, err := s.Put(strings.NewReader("hello"), sha); err != nil {
		t.Fatalf("same content again: %v", err)
	}
	if _, _, err := s.Put(strings.NewReader("other"), sha); err != ErrMismatch {
		t.Fatalf("mismatch: %v", err)
	}
	other, _, _ := s.Put(strings.NewReader("other"), "")
	time.Sleep(50 * time.Millisecond) // a file's time is as coarse as the system's clock tick: let "now" get past it
	if got := s.GC(map[string]bool{sha: true}, time.Hour); got != 0 {
		t.Fatalf("young blobs collected: %d", got)
	}
	if got := s.GC(map[string]bool{sha: true}, 0); got != 1 || s.Has(other) || !s.Has(sha) {
		t.Fatalf("gc removed %d; other %v, kept %v", got, s.Has(other), s.Has(sha))
	}
	if s.Has("../etc/passwd") || Valid("ABC") {
		t.Fatal("bad names accepted")
	}
}

func TestGCWithoutAStore(t *testing.T) {
	if n := In(t.TempDir()).GC(nil, 0); n != 0 {
		t.Fatalf("removed %d blobs of a store that does not exist", n)
	}
}
