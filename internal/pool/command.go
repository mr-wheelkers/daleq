package pool

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// CommandConfig describes a pool in config.json: a fixed list of slots and an optional shell command that heals
// one (it gets TASKD_POOL and TASKD_SLOT). Without a heal command a dirty slot is ready again at once.
type CommandConfig struct {
	Slots          []string `json:"slots"`
	Heal           string   `json:"heal,omitempty"`
	HealTimeoutSec int      `json:"heal_timeout_sec,omitempty"` // default 600
}

// CommandProvider is the Provider for a CommandConfig pool.
type CommandProvider struct {
	Name string
	CommandConfig
}

func (c CommandProvider) Provision(context.Context) ([]string, error) {
	seen := map[string]bool{}
	for _, s := range c.Slots {
		if s == "" || seen[s] {
			return nil, fmt.Errorf("pool %s: empty or duplicate slot %q", c.Name, s)
		}
		seen[s] = true
	}
	return c.Slots, nil
}

func (c CommandProvider) HealTimeout() time.Duration {
	if c.HealTimeoutSec <= 0 {
		return 10 * time.Minute
	}
	return time.Duration(c.HealTimeoutSec) * time.Second
}

func (c CommandProvider) Heal(ctx context.Context, slot string, log io.Writer) error {
	if c.CommandConfig.Heal == "" {
		return nil
	}
	cmd := proc.Shell(c.CommandConfig.Heal)
	cmd.Env = append(os.Environ(), "TASKD_POOL="+c.Name, "TASKD_SLOT="+slot, "CI=true")
	cmd.Stdout, cmd.Stderr = log, log
	proc.NewGroup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		proc.Kill(cmd.Process.Pid) // the whole group: heal scripts start simctl, adb, qemu…
		<-done
		return ctx.Err()
	}
}

func (c CommandProvider) Doctor(context.Context) []string {
	if len(c.Slots) == 0 {
		return []string{fmt.Sprintf("pool %s has no slots", c.Name)}
	}
	return nil
}
