package supervisor

import (
	"regexp"
	"testing"
)

// Windows programs end lines with CRLF: anchored patterns must still match, and the matched line that becomes the
// kill reason must not carry the \r.
func TestMatcherHandlesCRLF(t *testing.T) {
	m := &matcher{failOn: regexp.MustCompile(`^FATAL: .*full$`), readyOn: regexp.MustCompile(`listening$`)}
	m.feed([]byte("starting\r\nlistening\r\nFATAL: disk full\r\n"))
	if !m.readyHit {
		t.Error("ready_on with $ missed a CRLF line")
	}
	if m.failHit != "FATAL: disk full" {
		t.Errorf("fail hit %q", m.failHit)
	}
}
