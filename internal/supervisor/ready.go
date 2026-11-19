package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/probe"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// readyProbes builds the ready probes a job asked for (ready_http, ready_tcp, ready_cmd), in that order.
func readyProbes(spec Spec) ([]probe.Check, error) {
	var out []probe.Check
	if spec.ReadyHTTP != "" {
		c, err := probe.HTTP(spec.ReadyHTTP, spec.ReadyHosts)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if spec.ReadyTCP != "" {
		c, err := probe.TCP(spec.ReadyTCP, spec.ReadyHosts)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if spec.ReadyCmd != "" {
		if _, err := probeShell(spec); err != nil {
			return nil, fmt.Errorf("ready_cmd: %w", err)
		}
		out = append(out, cmdProbe(spec))
	}
	return out, nil
}

// probeShell is ready_cmd under the shell that runs the job's own command, pipefail included.
func probeShell(spec Spec) (*exec.Cmd, error) {
	cmd, err := proc.ShellNamed(spec.Shell, spec.ReadyCmd)
	if err != nil {
		return nil, err
	}
	if spec.Shell == "" && spec.Env["DALEQ_PIPEFAIL"] == "0" {
		cmd = proc.Shell(spec.ReadyCmd)
	}
	return cmd, nil
}

// cmdProbe is the probe for ready_cmd: the command runs like the job's (same shell, directory and environment),
// in its own process group with no input, and its output is dropped. Exit 0 means ready. An attempt that is not
// done when its time is up, or when the job ends, is killed with everything it started.
func cmdProbe(spec Spec) probe.Check {
	return probe.Check{Name: model.ByReadyCmd, Target: spec.ReadyCmd, Timeout: probe.CmdTimeout, Try: func(ctx context.Context) error {
		cmd, err := probeShell(spec)
		if err != nil {
			return err
		}
		cmd.Dir = spec.Cwd
		cmd.Env = buildEnv(spec.Path, spec.Env)
		proc.NewGroup(cmd)
		if err := cmd.Start(); err != nil { // stdin, stdout and stderr are the null device
			return err
		}
		if err := proc.Started(cmd); err != nil {
			_ = cmd.Wait()
			return err
		}
		pid := cmd.Process.Pid
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		select {
		case err := <-exited:
			if proc.GroupAlive(pid) { // what it left running does not stay
				proc.Kill(pid)
			}
			if err != nil {
				return fmt.Errorf("exit %d", exitCode(err))
			}
			return nil
		case <-ctx.Done():
			proc.Kill(pid)
			<-exited
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("still running after %s; killed", probe.CmdTimeout)
			}
			return ctx.Err()
		}
	}}
}

// prober polls a job's ready probes beside its command. The zero prober has none: ready never fires.
type prober struct {
	checks []probe.Check
	ready  chan string // the name of the check that passed
	cancel context.CancelFunc
	done   chan probe.Result
}

func startProbes(checks []probe.Check, opt probe.Options) *prober {
	p := &prober{checks: checks}
	if len(checks) == 0 {
		return p
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel, p.ready, p.done = cancel, make(chan string, 1), make(chan probe.Result, 1)
	go func() {
		r := probe.Poll(ctx, checks, opt)
		if r.By != "" {
			p.ready <- r.By
		}
		p.done <- r
	}()
	return p
}

// halt tells the polling to stop, without waiting for it.
func (p *prober) halt() {
	if p.cancel != nil {
		p.cancel()
	}
}

// wait stops the polling and returns when its last attempt is over, with each check's last failure.
func (p *prober) wait() map[string]string {
	if p.cancel == nil {
		return nil
	}
	p.cancel()
	return (<-p.done).Last
}

// target is what the named check probes.
func (p *prober) target(name string) string {
	for _, c := range p.checks {
		if c.Name == name {
			return c.Target
		}
	}
	return ""
}
