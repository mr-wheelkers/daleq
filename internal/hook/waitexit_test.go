package hook

import (
	"strings"
	"testing"
)

// daleq wait exits 1 at once for a job that failed, so a loop that only looks for success never ends. Only a loop
// that goes on for exit 6 (still running) is a way to wait longer.
func TestLoopOverDaleqWaitMustTestForStillRunning(t *testing.T) {
	for _, cmd := range []string{
		`until daleq wait 20261219-114557-1004 --max-wait 170 > /tmp/w4.txt 2>&1 && ! grep -q "keeps running" /tmp/w4.txt; do :; done; grep -E "RESULT|ALL DONE|finished" /tmp/w4.txt`,
		"until daleq wait 07db; do :; done",
		"until daleq wait 07db --max-wait 6; do :; done",
		"while ! daleq wait 07db --max-wait 110; do echo again; done",
		"until daleq wait 07db; [ $? -eq 0 ]; do :; done",
		"until daleq wait 07db\ndo\n  :\ndone",
		`bash -c 'until daleq wait 07db; do :; done'`,
	} {
		why := Check(cmd, false)
		if msg := Message(why, "Bash"); why != loopsOnWait || !strings.Contains(msg, "[ $? -ne 6 ]") || strings.Contains(msg, "Submit it to daleq") {
			t.Errorf("%s\n  why: %q", cmd, why)
		}
	}
	for _, cmd := range []string{
		"until daleq wait 07db --max-wait 110; [ $? -ne 6 ]; do :; done",
		"while daleq wait 07db --max-wait 110; [ $? -eq 6 ]; do :; done",
		`until daleq wait 07db; rc=$?; [ "$rc" != "6" ]; do :; done; exit $rc`,
		"until daleq wait 07db; (( $? != 6 )); do :; done",
		"until daleq wait 07db; do [ $? -eq 6 ] || break; done",
		"until daleq wait 07db; do n=$((n+1)); [ $n -gt 5 ] && break; done",
		"for id in a b c; do daleq wait $id; done",
		"while read id; do daleq wait $id; done < ids",
		"daleq wait 07db; echo $?",
		`git commit -m "until daleq wait 07db; do :; done"`,
	} {
		if why := Check(cmd, false); why != "" {
			t.Errorf("%s is turned away: %s", cmd, why)
		}
	}
	for cmd, want := range map[string]string{
		"do { daleq wait 07db --max-wait 110 } while ($LASTEXITCODE -ne 0)": loopsOnWait,
		"do { daleq wait 07db --max-wait 110 } until ($LASTEXITCODE -eq 0)": loopsOnWait,
		"do { daleq wait 07db --max-wait 110 } while ($LASTEXITCODE -eq 6)": "",
		"foreach ($id in $ids) { daleq wait $id }":                          "",
	} {
		if why := CheckPowerShell(cmd, false); why != want {
			t.Errorf("PowerShell %s: %q, want %q", cmd, why, want)
		}
	}
	if msg := Message(loopsOnWait, "PowerShell"); !strings.Contains(msg, "$LASTEXITCODE -eq 6") {
		t.Errorf("PowerShell message: %s", msg)
	}
}
