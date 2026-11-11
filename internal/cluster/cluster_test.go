package cluster

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/store"
)

func coordinator(t *testing.T) store.Paths {
	t.Helper()
	p := store.Paths{Root: t.TempDir()}
	if _, err := Init(p, "boss", "127.0.0.1:0", "127.0.0.1:7787"); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTok(t *testing.T, p store.Paths, node string) string {
	t.Helper()
	tok, _, err := NewToken(p, time.Hour, node)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func joinReq(t *testing.T, tok, id string) JoinRequest {
	t.Helper()
	csr, err := PrepareJoin(store.Paths{Root: t.TempDir()}, id)
	if err != nil {
		t.Fatal(err)
	}
	return JoinRequest{Token: tok, NodeID: id, CSR: csr}
}

func certOf(t *testing.T, res JoinResponse) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(res.Cert)
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Many joins racing with one token: exactly one gets a certificate, and only that one is on record.
func TestTokenWorksOnceUnderConcurrentJoins(t *testing.T) {
	p := coordinator(t)
	tok := newTok(t, p, "")
	const n = 16
	reqs := make([]JoinRequest, n)
	for i := range reqs {
		reqs[i] = joinReq(t, tok, "racer-"+string(rune('a'+i)))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for _, r := range reqs {
		wg.Add(1)
		go func(r JoinRequest) {
			defer wg.Done()
			if _, err := Admit(p, r, nil); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, ErrBadToken) {
				t.Errorf("unexpected refusal: %v", err)
			}
		}(r)
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d joins succeeded with one token", ok)
	}
	if m := Members(p); len(m) != 1 {
		t.Fatalf("members %+v", m)
	}
}

// A join may not take the coordinator's id, a member's, a removed node's or one the daemon knows; a refused id
// leaves the token usable. A token made for an id re-admits it and retires its earlier certificate.
func TestJoinRefusesTakenIDs(t *testing.T) {
	p := coordinator(t)
	first, err := Admit(p, joinReq(t, newTok(t, p, ""), "worker"), nil)
	if err != nil {
		t.Fatal(err)
	}
	old := certOf(t, first)
	if Refused(p, old) {
		t.Fatal("a fresh member is refused")
	}

	tok := newTok(t, p, "")
	known := func(id string) bool { return id == "synced" }
	for _, id := range []string{"boss", "worker", "synced"} {
		if _, err := Admit(p, joinReq(t, tok, id), known); !errors.Is(err, ErrIDTaken) {
			t.Fatalf("joined as %s: %v", id, err)
		}
	}
	if _, err := Admit(p, joinReq(t, tok, "fresh"), known); err != nil {
		t.Fatalf("the token did not survive refused ids: %v", err)
	}

	// A token for one id admits no other.
	readmit := newTok(t, p, "worker")
	if _, err := Admit(p, joinReq(t, readmit, "intruder"), nil); err == nil || !strings.Contains(err.Error(), "for node worker") {
		t.Fatalf("a token for worker admitted another id: %v", err)
	}
	second, err := Admit(p, joinReq(t, readmit, "worker"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !Refused(p, old) || Refused(p, certOf(t, second)) {
		t.Fatal("re-admit did not replace the old certificate")
	}
	// Not even a token for it hands out the coordinator's id.
	if _, err := Admit(p, joinReq(t, newTok(t, p, "boss"), "boss"), nil); !errors.Is(err, ErrIDTaken) {
		t.Fatalf("joined as the coordinator: %v", err)
	}
}

// Removing a node revokes its certificates by serial; it comes back only with a token made for it.
func TestRemoveRevokesBySerial(t *testing.T) {
	p := coordinator(t)
	res, err := Admit(p, joinReq(t, newTok(t, p, ""), "worker"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := certOf(t, res)
	if err := Deny(p, "worker"); err != nil {
		t.Fatal(err)
	}
	if !Refused(p, c) {
		t.Fatal("removed certificate accepted")
	}
	if _, err := Admit(p, joinReq(t, newTok(t, p, ""), "worker"), nil); !errors.Is(err, ErrIDTaken) {
		t.Fatalf("a removed node rejoined with a plain token: %v", err)
	}
	back, err := Admit(p, joinReq(t, newTok(t, p, "worker"), "worker"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !Refused(p, c) || Refused(p, certOf(t, back)) {
		t.Fatal("re-admit after removal: wrong certificate accepted")
	}
}
