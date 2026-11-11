package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
)

// An upload that stops making progress is abandoned after BlobStall and tried again; a refusal is not retried.
func TestBlobUploadStallIsAbandonedAndRetried(t *testing.T) {
	oldStall, oldRetries := BlobStall, blobRetries
	BlobStall, blobRetries = 300*time.Millisecond, []time.Duration{10 * time.Millisecond}
	defer func() { BlobStall, blobRetries = oldStall, oldRetries }()

	var puts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut:
			if puts.Add(1) == 1 {
				_, _ = io.CopyN(io.Discard, r.Body, 10) // read a little, then hang like a dead link
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
				}
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()
	st := blob.Store{Root: t.TempDir()}
	sha, _, err := st.Put(strings.NewReader(strings.Repeat("x", 4<<20)), "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	r := NewRemote(strings.TrimPrefix(srv.URL, "https://"), cfg)

	start := time.Now()
	if err := r.putBlob(st, sha, true); err != nil {
		t.Fatalf("upload not retried after the stall: %v", err)
	}
	if puts.Load() != 2 || time.Since(start) > 5*time.Second {
		t.Fatalf("%d PUTs in %s", puts.Load(), time.Since(start))
	}

	// Without retries (a submit's snapshot), the stall is an error at once.
	puts.Store(0)
	if err := r.putBlob(st, sha, false); err == nil || !strings.Contains(err.Error(), "no progress") {
		t.Fatalf("want a stall error, got %v", err)
	}
}

// Blob transfers do not share the connection calls use: a call goes through while an upload hangs.
func TestCallsDoNotWaitBehindAnUpload(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			_, _ = io.CopyN(io.Discard, r.Body, 10)
			select {
			case <-release:
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	defer close(release)
	st := blob.Store{Root: t.TempDir()}
	sha, _, _ := st.Put(strings.NewReader(strings.Repeat("y", 8<<20)), "")
	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.NextProtos = []string{"h2", "http/1.1"}
	r := NewRemote(strings.TrimPrefix(srv.URL, "https://"), cfg)
	go func() { _ = r.putBlob(st, sha, false) }()
	time.Sleep(200 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		res, err := r.http.Get(srv.URL + "/v1/rpc")
		if err == nil {
			res.Body.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a call waited behind a hanging upload")
	}
}
