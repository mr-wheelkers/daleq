package project

import (
	"fmt"

	"github.com/mr-wheelkers/daleq/internal/tomlite"
)

// setVerify reads [verify] tasks: the tasks that must pass before an agent may stop (`daleq hook stop`). It only
// names tasks; what they run, where and with which environment stays in [tasks.NAME], under the same rules.
func (c *config) setVerify(v tomlite.Value) error {
	names, ok := v.Strings()
	if !ok {
		return fmt.Errorf("verify.tasks must be an array of task names")
	}
	for _, n := range names {
		if !taskName.MatchString(n) {
			return fmt.Errorf("verify.tasks: %q is not a task name", n)
		}
	}
	c.verify = names // the local file replaces the committed list; an empty one turns the check off on this machine
	return nil
}

// Verify returns the tasks the project of the checkout holding dir wants to pass before an agent stops, in the
// order of [verify] tasks, and the checkout's root. No tasks and no error means the project did not opt in. An
// error means the config is broken or names something that cannot be checked: the caller must not hold anyone on it.
func Verify(dir string) (root string, tasks []string, err error) {
	cfg, root, err := load(dir)
	if cfg == nil || err != nil {
		return root, nil, err
	}
	seen := map[string]bool{}
	for _, n := range cfg.verify {
		t, ok := cfg.tasks[n]
		switch {
		case !ok:
			return root, nil, fmt.Errorf("%s: [verify] names the task %q, which is not defined (%s)", File, n, taskNames(cfg))
		case t.ReadyOn != "":
			return root, nil, fmt.Errorf("%s: [verify] names the task %q, which is a server (ready_on) and never finishes", File, n)
		case t.ReadyHTTP != "" || t.ReadyTCP != "" || t.ReadyCmd != "":
			// A ready probe makes a task a server as ready_on does (model.Request.HasReadyCheck).
			return root, nil, fmt.Errorf("%s: [verify] names the task %q, which is a server (a ready probe) and never finishes", File, n)
		}
		if !seen[n] {
			seen[n] = true
			tasks = append(tasks, n)
		}
	}
	return root, tasks, nil
}
