package proc

import (
	"context"
	"os/exec"
	"time"
)

// killWait is how long RunTree waits for a killed tree before it leaves it behind.
const killWait = 2 * time.Second

// RunTree runs c, which must not come from exec.CommandContext, until it ends or ctx does. When ctx ends first, c
// and everything it started are asked to stop, killed after grace, and ctx's error is returned.
//
// It returns then even if they do not go: a process in a read from a network share that stopped answering cannot be
// killed until the share is back. Such a process may still write to c.Stdout and c.Stderr, so after an error for
// which ctx.Err() is set the caller must not read them.
func RunTree(ctx context.Context, c *exec.Cmd, grace time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	NewGroup(c)
	if err := c.Start(); err != nil {
		return err
	}
	if err := Started(c); err != nil {
		_ = c.Wait()
		return err
	}
	done := make(chan error, 1) // Wait also waits for children that hold c's output
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	pid := c.Process.Pid
	Terminate(pid) // git removes its lock and temporary files on this, not on a kill
	select {
	case <-done:
	case <-time.After(grace):
	}
	if GroupAlive(pid) {
		Kill(pid)
		select {
		case <-done:
		case <-time.After(killWait):
		}
	}
	return ctx.Err()
}
