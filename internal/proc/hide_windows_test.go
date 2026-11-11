//go:build windows

package proc

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestHiddenSetsNoWindow(t *testing.T) {
	c := Hidden(exec.Command("git", "--version"))
	if c.SysProcAttr == nil || !c.SysProcAttr.HideWindow || c.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("%+v", c.SysProcAttr)
	}
	// DETACHED_PROCESS and CREATE_NO_WINDOW don't mix (the latter is ignored); a detached command stays as it is.
	d := exec.Command("x")
	Detach(d)
	Hidden(d)
	if d.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW != 0 {
		t.Fatal("added CREATE_NO_WINDOW to a detached command")
	}
	if out, err := Hidden(exec.Command("cmd.exe", "/c", "echo ok")).Output(); err != nil || string(out) != "ok\r\n" {
		t.Fatalf("%q %v", out, err)
	}
}
