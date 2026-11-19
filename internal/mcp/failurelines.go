package mcp

import (
	"regexp"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
)

var (
	highlightRE = regexp.MustCompile(highlightLines)
	offsetRE    = regexp.MustCompile(`^\d+: `)
)

// FailureLines returns up to n lines that say why a finished job failed, first failure first: the highlights a
// failed daleq_wait shows (failure lines above the tail), then the failure lines of the tail, and when the output
// has none that daleq knows, the tail's last lines. For callers that have room for a few lines only (the Stop hook).
func FailureLines(cl client.Client, v model.View, n int) []string {
	var out []string
	for _, h := range highlights(cl, v) {
		out = append(out, offsetRE.ReplaceAllString(h, ""))
	}
	tail := strings.Split(strings.TrimRight(v.Tail, "\n"), "\n")
	for _, l := range tail {
		if highlightRE.MatchString(l) && !notFailure.MatchString(l) {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		for _, l := range tail {
			if strings.TrimSpace(l) != "" {
				out = append(out, l)
			}
		}
		if len(out) > n {
			out = out[len(out)-n:]
		}
	}
	if len(out) > n {
		out = out[:n]
	}
	return out
}
