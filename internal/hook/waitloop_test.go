package hook

import (
	"strings"
	"testing"
)

// A loop that asks daleq about a job between sleeps is a wait written by hand, and often one that never ends. The
// answer names daleq wait, not "submit it to daleq".
func TestLoopOverDaleqStatusIsPointedToWait(t *testing.T) {
	for _, cmd := range []string{
		`until ! daleq status 20261204-140348-07db | grep -q "running\|queued"; do sleep 20; done`,
		`until daleq status | grep 07db | grep -qE "succeeded|failed|cancelled|timeout|killed"; do sleep 30; done`,
		`while daleq list | grep -q running; do sleep 10; done`,
		`while true; do daleq logs 07db --tail 5; sleep 30; done`,
		`for i in $(seq 1 100); do daleq.exe status 07db --json | grep -q succeeded && break; sleep 15; done`,
	} {
		why := Check(cmd, false)
		if why == "" {
			t.Errorf("not turned away: %s", cmd)
			continue
		}
		if cmd[:10] == "while true" { // an endless loop is turned away as one, whatever it runs
			continue
		}
		msg := Message(why, "Bash")
		if why != pollsDaleq || !strings.Contains(msg, "`daleq wait ID`") || strings.Contains(msg, "Submit it to daleq") ||
			!strings.Contains(msg, "daleq status ID --state") || !strings.HasSuffix(msg, "DALEQ_HOOK=off.\n") {
			t.Errorf("%s\n  why: %s\n  message: %s", cmd, why, msg)
		}
	}
	// Other polling loops keep their answer, and a loop over daleq wait is the supported way to wait longer.
	if why := Check("until curl -sf localhost:8080; do sleep 1; done", false); why != "is a polling loop" {
		t.Errorf("a loop that does not ask daleq: %q", why)
	}
	for _, cmd := range []string{
		"until daleq wait 07db --max-wait 110; [ $? -ne 6 ]; do :; done",
		"daleq status 07db --state",
		"daleq status 07db | grep running",
	} {
		if why := Check(cmd, false); why != "" {
			t.Errorf("%s is turned away: %s", cmd, why)
		}
	}
}
