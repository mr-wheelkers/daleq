//go:build darwin || linux

package awake

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// holdWhile runs name args… cat, with cat's stdin a pipe from this process: the tool holds the machine awake for as
// long as cat runs, and cat ends at EOF, when release closes the pipe or this process dies.
func holdWhile(name string, args ...string) (Held, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return Held{}, fmt.Errorf("%w: %s not found", ErrUnsupported, name)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return Held{}, err
	}
	cmd := exec.Command(path, append(args, "cat")...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r, nil, &stderr
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return Held{}, err
	}
	r.Close() // the child has it
	done := make(chan error, 1)
	ended := make(chan struct{})
	go func() { done <- cmd.Wait(); close(ended) }()
	select {
	case err := <-done: // refused at once (e.g. logind said no)
		w.Close()
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return Held{}, fmt.Errorf("%s: %s", name, msg)
	case <-time.After(300 * time.Millisecond):
	}
	return Held{Done: ended, Release: func() {
		w.Close()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-ended
		}
	}}, nil
}
