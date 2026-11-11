//go:build !windows

package server

import (
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// A three-stage chain submitted at once: each stage waits for the one before, starts with its output, and the
// last one sees what the first one made, all through a node with a home of its own.
func TestPipelineChain(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	far := ownHomeNode(t, d, "far")
	stop := make(chan struct{})
	defer close(stop)
	go far.Run(stop)

	a := req(t, "sleep 0.3; mkdir -p dist && echo made-by-a > dist/a.txt")
	a.Outputs = []string{"dist"}
	va, err := d.Submit(a)
	if err != nil {
		t.Fatal(err)
	}
	b := req(t, "mkdir -p out && cat dist/a.txt > out/b.txt && echo and-b >> out/b.txt")
	b.Inputs, b.Outputs = []model.Input{{Job: va.ID, Name: "dist"}}, []string{"out"}
	vb, err := d.Submit(b)
	if err != nil {
		t.Fatal(err)
	}
	c := req(t, "cat x/out/b.txt")
	c.Inputs = []model.Input{{Job: vb.ID, Name: "out", As: "x"}}
	vc, err := d.Submit(c)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := d.Status(vc.ID); s.State != model.Queued || !strings.HasPrefix(s.Waiting, "after "+vb.ID) {
		t.Fatalf("c: %s %q", s.State, s.Waiting)
	}
	vc = waitDone(t, d, vc.ID)
	if vc.State != model.Succeeded || !strings.Contains(vc.Tail, "made-by-a") || !strings.Contains(vc.Tail, "and-b") {
		t.Fatalf("c: %s %s\n%s", vc.State, vc.KillReason, vc.Tail)
	}
	if vb, _ = d.Status(vb.ID); vb.Outputs["out"].Blob == "" || vb.Outputs["out"].Files != 1 {
		t.Fatalf("b's outputs: %+v", vb.Outputs)
	}
}

func TestPipelineFailureCancelsDownstream(t *testing.T) {
	d, a := coordinatorOnly(t, Config{})
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 30e6
	go a.Run(stop)

	up, _ := d.Submit(req(t, "exit 3"))
	r := req(t, "echo never")
	r.After = []string{up.ID}
	down, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	if down = waitDone(t, d, down.ID); down.State != model.Cancelled || !strings.Contains(down.KillReason, "upstream "+up.ID+" failed") {
		t.Fatalf("%s %q", down.State, down.KillReason)
	}

	// An output that was never produced fails the job that promised it, and its dependents never start.
	m := req(t, "true")
	m.Outputs = []string{"nothing-here"}
	vm, _ := d.Submit(m)
	n := req(t, "echo never")
	n.Inputs = []model.Input{{Job: vm.ID, Name: "nothing-here"}}
	vn, _ := d.Submit(n)
	if vm = waitDone(t, d, vm.ID); vm.State != model.Failed || !strings.Contains(vm.KillReason, "was not produced") {
		t.Fatalf("%s %q", vm.State, vm.KillReason)
	}
	if vn = waitDone(t, d, vn.ID); vn.State != model.Cancelled {
		t.Fatalf("dependent: %s", vn.State)
	}

	// Asking for an output the upstream job never declared is refused at submit.
	bad := req(t, "true")
	bad.Inputs = []model.Input{{Job: up.ID, Name: "dist"}}
	if _, err := d.Submit(bad); err == nil || !strings.Contains(err.Error(), "declares no output") {
		t.Fatalf("%v", err)
	}

	// Paths that leave the cwd on any OS are refused, not only on the coordinator's: the job may run on a
	// Windows node, where \ is a separator and C: a drive.
	for _, p := range []string{`..\..\x`, `a\..\..\x`, `C:\x`, `\\srv\share`, "../x", "/abs"} {
		as := req(t, "true")
		as.Inputs = []model.Input{{Job: vm.ID, Name: "nothing-here", As: p}}
		if _, err := d.Submit(as); err == nil || !strings.Contains(err.Error(), "as must be") {
			t.Errorf("as %q: %v", p, err)
		}
		out := req(t, "true")
		out.Outputs = []string{p}
		if _, err := d.Submit(out); err == nil || !strings.Contains(err.Error(), "must be a path inside") {
			t.Errorf("output %q: %v", p, err)
		}
	}
}
