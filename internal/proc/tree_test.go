//go:build !windows

package proc

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A command whose child holds its output and ignores SIGTERM (git fetch and its upload-pack on a hung share) is
// over when the context is: the child goes too, and nobody waits for it.
func TestRunTreeStopsTheChildrenToo(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	c := exec.Command("sh", "-c", `sh -c 'trap "" TERM; echo $$ > "$0.tmp"; mv "$0.tmp" "$0"; while :; do sleep 0.1; done' "$0" & wait`, pidFile)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunTree(ctx, c, 200*time.Millisecond) }()
	child := 0
	for end := time.Now().Add(10 * time.Second); child == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(pidFile)
		child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	if child == 0 {
		t.Fatal("the child never started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		Kill(c.Process.Pid)
		t.Fatal("still waiting for the child after the cancel")
	}
	for end := time.Now().Add(5 * time.Second); Alive(child); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the child %d still runs", child)
		}
	}
}

func TestRunTreeReturnsTheCommandsOutcome(t *testing.T) {
	var out bytes.Buffer
	c := exec.Command("sh", "-c", "echo hi; exit 3")
	c.Stdout = &out
	err := RunTree(context.Background(), c, time.Second)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 || out.String() != "hi\n" {
		t.Fatalf("err %v, output %q", err, out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunTree(ctx, exec.Command("true"), time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("started although cancelled: %v", err)
	}
}
