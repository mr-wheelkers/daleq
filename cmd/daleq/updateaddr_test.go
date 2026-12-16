package main

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

// A node's updater reaches the coordinator at any address the node knows, not only the saved one: that one may be a
// name that stopped resolving while the daemon still syncs over a connection it opened earlier.
func TestUpdaterTriesEveryAddressOfTheCoordinator(t *testing.T) {
	var asked []string
	open := func(serves string) func(string) (io.ReadCloser, error) {
		return func(addr string) (io.ReadCloser, error) {
			asked = append(asked, addr)
			if addr != serves {
				return nil, errors.New("dial " + addr + ": no such host")
			}
			return io.NopCloser(strings.NewReader("binary from " + addr)), nil
		}
	}
	read := func(rc io.ReadCloser) string {
		b, _ := io.ReadAll(rc)
		rc.Close()
		return string(b)
	}
	known := []string{"coord-name:7787", "10.0.0.5:7787", "", "coord-name:7787", "10.0.0.9:7787"}

	// The saved address works: nothing else is asked.
	rc, err := blobFromAny(known, func() []string { t.Fatal("asked the network"); return nil }, open("coord-name:7787"))
	if err != nil || read(rc) != "binary from coord-name:7787" || len(asked) != 1 {
		t.Fatalf("%v %v", err, asked)
	}
	// It does not: the next known address that serves it, each tried once.
	asked = nil
	rc, err = blobFromAny(known, nil, open("10.0.0.9:7787"))
	if err != nil || read(rc) != "binary from 10.0.0.9:7787" ||
		!reflect.DeepEqual(asked, []string{"coord-name:7787", "10.0.0.5:7787", "10.0.0.9:7787"}) {
		t.Fatalf("%v %v", err, asked)
	}
	// None of them: whoever answers for the cluster on the local network.
	asked = nil
	rc, err = blobFromAny(known, func() []string { return []string{"10.0.0.5:7787", "10.0.0.77:7787"} }, open("10.0.0.77:7787"))
	if err != nil || read(rc) != "binary from 10.0.0.77:7787" || len(asked) != 4 {
		t.Fatalf("%v %v", err, asked)
	}
	// Nothing serves it: the first failure, and how much else was tried.
	_, err = blobFromAny(known, func() []string { return nil }, open("nowhere"))
	if err == nil || !strings.Contains(err.Error(), "dial coord-name:7787: no such host") || !strings.Contains(err.Error(), "2 other addresses") {
		t.Fatalf("%v", err)
	}
	if _, err = blobFromAny(nil, nil, open("x")); err == nil || !strings.Contains(err.Error(), "knows no address") {
		t.Fatalf("%v", err)
	}
}
