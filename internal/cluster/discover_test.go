package cluster

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"
)

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// A node finds its coordinator by the cluster's CA fingerprint, wherever the coordinator's machine is now. The
// test asks over the loopback address, where broadcasts do not go.
func TestDiscoverFindsTheCoordinatorOfItsCluster(t *testing.T) {
	old := DiscoverExtra
	DiscoverExtra = []string{"127.0.0.1"}
	t.Cleanup(func() { DiscoverExtra = old })
	port := freeUDPPort(t)
	stop := make(chan struct{})
	var said []string
	logf := func(format string, args ...any) { said = append(said, format) }
	if err := ServeDiscovery(":"+strconv.Itoa(port), "fp-ours", "coord", "1.2.3", stop, logf); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	want := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	found := Discover(ctx, "fp-ours", port, time.Second)
	ok := false
	for _, a := range found {
		ok = ok || a == want
	}
	if !ok {
		t.Fatalf("found %v, want %s among them", found, want)
	}
	// Another cluster's question gets no answer: a coordinator does not say that it is there to someone who does
	// not know its CA.
	if found := Discover(ctx, "fp-theirs", port, 300*time.Millisecond); len(found) != 0 {
		t.Errorf("answered a question about another cluster: %v", found)
	}
	// A context that ends sooner than the wait ends the question.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	began := time.Now()
	Discover(short, "fp-theirs", port, 5*time.Second)
	cancel()
	if time.Since(began) > 2*time.Second {
		t.Errorf("the question outlived its context: %s", time.Since(began))
	}
	close(stop)
	time.Sleep(100 * time.Millisecond)
	if found := Discover(ctx, "fp-ours", port, 300*time.Millisecond); len(found) != 0 {
		t.Errorf("still answering after it stopped: %v", found)
	}
	if len(said) == 0 {
		t.Error("the coordinator's log does not say that it was asked")
	}
}

// An answer is a hint: junk, an answer to another question and an answer for another cluster are not addresses.
func TestDiscoverIgnoresAnswersThatAreNotForIt(t *testing.T) {
	old := DiscoverExtra
	DiscoverExtra = []string{"127.0.0.1"}
	t.Cleanup(func() { DiscoverExtra = old })
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	port := conn.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 1500)
		for {
			_, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			for _, reply := range []string{
				`not json`,
				`{"daleq":"here","cluster":"fp-ours","nonce":"someone else's","port":"7787"}`,
				`{"daleq":"here","cluster":"fp-theirs","nonce":"x","port":"7787"}`,
				`{"daleq":"find","cluster":"fp-ours","nonce":"x"}`,
				`{"daleq":"here","cluster":"fp-ours","nonce":"x","port":"0; rm -rf"}`,
			} {
				conn.WriteToUDP([]byte(reply), from)
			}
		}
	}()
	if found := Discover(context.Background(), "fp-ours", port, 400*time.Millisecond); len(found) != 0 {
		t.Errorf("took %v for the coordinator", found)
	}
	if Port("host:7790") != 7790 || Port("host") != DefaultPort || Port("") != DefaultPort {
		t.Error("Port")
	}
}
