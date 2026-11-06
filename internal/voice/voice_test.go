package voice

import "testing"

func TestSay(t *testing.T) {
	defer func(p bool) { Plain = p }(Plain)
	Plain = false
	if got := Say("stopping process group %d", "PROCESS GROUP %d WILL BE TERMINATED."); got != "PROCESS GROUP %d WILL BE TERMINATED." {
		t.Errorf("default voice = %q", got)
	}
	Plain = true
	if got := Say("stopping process group %d", "PROCESS GROUP %d WILL BE TERMINATED."); got != "stopping process group %d" {
		t.Errorf("plain voice = %q", got)
	}
}
