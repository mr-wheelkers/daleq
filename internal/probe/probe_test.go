package probe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fast() Options { return Options{First: 10 * time.Millisecond, Max: 40 * time.Millisecond} }

func TestValidateKeepsProbesOnThisMachine(t *testing.T) {
	for _, ok := range []struct{ http, tcp string }{
		{"http://localhost:3000/health", ""}, {"https://127.0.0.1:8443/", ""}, {"http://[::1]:3000", ""},
		{"http://LOCALHOST/", ""}, {"http://app.localhost:3000/", ""}, {"http://127.8.9.10/", ""},
		{"", "localhost:5432"}, {"", "127.0.0.1:5432"}, {"", "[::1]:5432"}, {"", ":5432"},
	} {
		if err := Validate(ok.http, ok.tcp, nil); err != nil {
			t.Errorf("%+v refused: %v", ok, err)
		}
	}
	for _, bad := range []struct{ http, tcp, want string }{
		{"http://example.com/", "", "only reach this machine"},
		{"http://10.0.0.5:8080/", "", "only reach this machine"},
		{"http://169.254.169.254/latest/meta-data", "", "only reach this machine"},
		{"http://0.0.0.0:3000/", "", "only reach this machine"},
		{"http://localhost.example.com/", "", "only reach this machine"},
		{"http://127.0.0.1.example.com/", "", "only reach this machine"},
		{"http://user:secret@localhost/", "", "user or password"},
		{"ftp://localhost/", "", "http:// or https://"},
		{"localhost:3000", "", "http:// or https://"},
		{"http://localhost:99999/", "", "port"},
		{"", "db.internal:5432", "only reach this machine"},
		{"", "192.168.1.1:22", "only reach this machine"},
		{"", "localhost", "HOST:PORT"},
		{"", "localhost:http", "port"},
		{"", "localhost:0", "port"},
	} {
		err := Validate(bad.http, bad.tcp, nil)
		if err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

func TestReadyHostsAdmitNamedHostsOnly(t *testing.T) {
	allowed := []string{"db.internal", " 10.0.0.5 "}
	if err := Validate("http://DB.internal:8080/", "10.0.0.5:5432", allowed); err != nil {
		t.Fatal(err)
	}
	if err := Validate("http://other.internal/", "", allowed); err == nil {
		t.Fatal("a host that is not named was admitted")
	}
	if err := Validate("http://example.com/", "example.org:443", []string{AnyHost}); err != nil {
		t.Fatal(err)
	}
	if err := Validate("http://example.com/", "", []string{""}); err == nil {
		t.Fatal("an empty entry admitted a host")
	}
}

func TestHTTPProbeIsReadyOn2xxAnd3xxOnly(t *testing.T) {
	var status atomic.Int32
	var followed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Store(true)
		}
		if s := int(status.Load()); s >= 300 && s < 400 {
			http.Redirect(w, r, "/elsewhere", s)
		} else {
			w.WriteHeader(s)
		}
	}))
	defer srv.Close()
	c, err := HTTP(srv.URL+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	for code, ready := range map[int]bool{200: true, 204: true, 302: true, 404: false, 500: false, 503: false} {
		status.Store(int32(code))
		err := c.Try(context.Background())
		if (err == nil) != ready {
			t.Errorf("status %d: ready=%v, err %v", code, err == nil, err)
		}
		if err != nil && !strings.Contains(err.Error(), "answered") {
			t.Errorf("status %d: %v", code, err)
		}
	}
	if followed.Load() {
		t.Error("the probe followed a redirect")
	}
}

func TestHTTPProbeAcceptsALocalServersOwnCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c, err := HTTP(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Try(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestProbesFailBrieflyWhenNothingListens(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c, err := TCP(addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := HTTP("http://"+addr+"/", nil)
	for _, c := range []Check{c, h} {
		// The error is the cause alone ("connection refused"), without the target the caller already names.
		err := c.Try(context.Background())
		if err == nil || strings.Contains(err.Error(), addr) || (runtime.GOOS != "windows" && err.Error() != "connection refused") {
			t.Fatalf("%s: %v", c.Name, err)
		}
	}
}

func TestTCPProbeConnects(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := TCP(l.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Try(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if c, err = TCP(":"+port, nil); err != nil { // no host = this machine
		t.Fatal(err)
	}
	if err := c.Try(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A name admitted as this machine must still be this machine when the connection is made (a hosts file or a DNS
// answer may say otherwise).
func TestLocalDialerRefusesOtherAddresses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := dialer(true).DialContext(ctx, "tcp", "192.0.2.1:9") // TEST-NET-1: nothing is sent
	if err == nil {
		conn.Close()
		t.Fatal("connected")
	}
	if !errors.Is(err, errNotLocal) || brief(err) != errNotLocal {
		t.Fatalf("%v", err)
	}
}

func TestPollReturnsTheFirstCheckToPassAndBacksOff(t *testing.T) {
	var tries []time.Time
	never := Check{Name: "ready_tcp", Timeout: time.Second, Try: func(context.Context) error { return errors.New("connection refused") }}
	later := Check{Name: "ready_cmd", Timeout: time.Second, Try: func(context.Context) error {
		tries = append(tries, time.Now())
		if len(tries) < 6 {
			return errors.New("exit 1")
		}
		return nil
	}}
	began := time.Now()
	res := Poll(context.Background(), []Check{never, later}, fast())
	if res.By != "ready_cmd" || res.Last["ready_tcp"] != "connection refused" {
		t.Fatalf("%+v", res)
	}
	// 10, 15, 22, 33, 40, 40 ms: the gaps grow, up to Max.
	if first, last := tries[1].Sub(tries[0]), tries[5].Sub(tries[4]); last < 35*time.Millisecond || first > last {
		t.Fatalf("no backoff: first gap %s, last gap %s", first, last)
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestPollEndsWithItsContextAndCutsAnAttemptShort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	var ended atomic.Bool
	hung := Check{Name: "ready_cmd", Timeout: time.Minute, Try: func(ctx context.Context) error {
		close(started)
		<-ctx.Done() // an attempt gives up when its context ends
		ended.Store(true)
		return nil // even an answer that arrives now does not count
	}}
	done := make(chan Result, 1)
	go func() { done <- Poll(ctx, []Check{hung}, fast()) }()
	<-started
	cancel()
	select {
	case res := <-done:
		if res.By != "" || !ended.Load() {
			t.Fatalf("%+v, attempt ended %v", res, ended.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Poll outlived its context")
	}
}

func TestPollGivesEachAttemptItsOwnTimeout(t *testing.T) {
	var n atomic.Int32
	slow := Check{Name: "ready_http", Timeout: 30 * time.Millisecond, Try: func(ctx context.Context) error {
		if n.Add(1) == 1 {
			<-ctx.Done()
			return brief(ctx.Err())
		}
		return nil
	}}
	res := Poll(context.Background(), []Check{slow}, fast())
	if res.By != "ready_http" || n.Load() != 2 {
		t.Fatalf("%+v after %d attempts", res, n.Load())
	}
}
