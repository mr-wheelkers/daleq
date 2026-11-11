package awake

import (
	"fmt"
	"os"
	"strings"
)

type system struct{}

// Hold takes a logind inhibitor lock (systemd-inhibit) against sleep and idle. Without systemd-logind there is no
// standard way, and in WSL sleep belongs to the Windows host (run daleq there, or a node of it).
func (system) Hold(reason string) (Held, error) {
	if wsl() {
		return Held{}, fmt.Errorf("%w: in WSL, sleep is the Windows host's to stop (daleq on Windows can)", ErrUnsupported)
	}
	if reason == "" {
		reason = "daleq has work running"
	}
	return holdWhile("systemd-inhibit", "--what=sleep:idle", "--who=daleq", "--why="+reason, "--mode=block")
}

func wsl() bool {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft")
}
