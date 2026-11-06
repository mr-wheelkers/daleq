// Package voice gives a few of daleq's sentences a clipped Dalek cadence ("PROCESS GROUP 3145199 WILL BE
// TERMINATED."). Only a handful, here and there: everything else, and all data (ids, paths, commands, states,
// JSON, MCP and hook output), stays plain. DALEQ_VOICE=plain turns even those few back to ordinary prose.
package voice

import "os"

// Plain is true when DALEQ_VOICE=plain. Detached supervisors inherit it from the daemon's environment.
var Plain = os.Getenv("DALEQ_VOICE") == "plain"

// Say picks a sentence. Both versions take the same format arguments in the same order.
func Say(plain, dalek string) string {
	if Plain {
		return plain
	}
	return dalek
}
