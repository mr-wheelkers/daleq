// Package shell is a plugin for devices that have no plugin of their own: pools are described in config.json as a
// list of slot ids plus an optional shell command that heals one slot.
//
//	{"plugins": {"shell": {"phones": {"slots": ["R5CT…", "R5CW…"], "heal": "adb -s $DALEQ_SLOT reboot", "heal_timeout_sec": 300}}}}
//
// Jobs are ordinary commands that ask for slots (`daleq submit --resource phones -- ./ui-tests.sh`); they find the
// ids in DALEQ_SLOT_PHONES. The heal command gets DALEQ_POOL and DALEQ_SLOT and runs as a watched heal job like any
// plugin's heal. Without a heal command a dirty slot is ready again as soon as its heal job runs.
package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"sort"
	"time"

	"github.com/mr-wheelkers/daleq/internal/plugin"
)

// PoolConfig is one pool in config.json.
type PoolConfig struct {
	Slots          []string `json:"slots"`
	Heal           string   `json:"heal,omitempty"`
	HealTimeoutSec int      `json:"heal_timeout_sec,omitempty"` // default 600
}

// Plugin is the shell plugin.
type Plugin struct{}

func init() { plugin.Register(Plugin{}) }

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func (Plugin) Name() string { return "shell" }

func parse(raw json.RawMessage) (map[string]PoolConfig, error) {
	pools := map[string]PoolConfig{}
	if len(raw) == 0 {
		return pools, nil
	}
	if err := json.Unmarshal(raw, &pools); err != nil {
		return nil, fmt.Errorf("plugins.shell: %w", err)
	}
	for name, p := range pools {
		if !nameRE.MatchString(name) {
			return nil, fmt.Errorf("plugins.shell: pool name %q: use lowercase letters, digits, - and _", name)
		}
		seen := map[string]bool{}
		for _, s := range p.Slots {
			if s == "" || seen[s] {
				return nil, fmt.Errorf("plugins.shell: pool %s: empty or duplicate slot %q", name, s)
			}
			seen[s] = true
		}
		if len(p.Slots) == 0 {
			return nil, fmt.Errorf("plugins.shell: pool %s has no slots", name)
		}
	}
	return pools, nil
}

func (Plugin) Pools(raw json.RawMessage) ([]plugin.PoolSpec, error) {
	pools, err := parse(raw)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(pools))
	for name := range pools {
		names = append(names, name)
	}
	sort.Strings(names)
	var specs []plugin.PoolSpec
	for _, name := range names {
		specs = append(specs, plugin.PoolSpec{Name: name, Size: len(pools[name].Slots), IDs: pools[name].Slots})
	}
	return specs, nil
}

// Prepare refuses plugin jobs: shell pools serve ordinary commands.
func (Plugin) Prepare(context.Context, plugin.PrepareRequest) (plugin.Prepared, error) {
	return plugin.Prepared{}, errors.New("the shell plugin runs no jobs of its own: submit your command with --resource POOL")
}

func (Plugin) Run(context.Context, plugin.Env, plugin.Job) plugin.Result {
	return plugin.Result{Status: plugin.Infra, Summary: "the shell plugin runs no jobs of its own"}
}

func (Plugin) Heal(ctx context.Context, env plugin.Env, s plugin.Slot) error {
	pools, err := parse(env.Config())
	if err != nil {
		return err
	}
	p, ok := pools[s.Pool]
	if !ok || s.Index < 1 || s.Index > len(p.Slots) {
		return fmt.Errorf("slot %s is no longer in plugins.shell", s.ID())
	}
	if p.Heal == "" {
		return nil
	}
	id := p.Slots[s.Index-1]
	timeout := time.Duration(p.HealTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	env.Phase("healing " + id)
	argv := []string{"/bin/sh", "-c", p.Heal}
	if runtime.GOOS == "windows" {
		argv = []string{"cmd", "/C", p.Heal}
	}
	r := env.Exec(ctx, argv, plugin.ExecOptions{Timeout: timeout,
		Env: map[string]string{"DALEQ_POOL": s.Pool, "DALEQ_SLOT": id}})
	switch {
	case r.OK():
		return nil
	case r.TimedOut:
		return fmt.Errorf("heal of %s timed out after %s", id, timeout)
	case r.IdleKilled:
		return fmt.Errorf("heal of %s went silent and was stopped", id)
	case r.Cancelled:
		return fmt.Errorf("heal of %s was cancelled", id)
	}
	return fmt.Errorf("heal of %s exited %d", id, r.ExitCode)
}
