package model

// The checks that can make a job ready, as recorded in Job.ReadyBy and Status.ReadyBy.
const (
	ByReadyOn   = "ready_on"
	ByReadyHTTP = "ready_http"
	ByReadyTCP  = "ready_tcp"
	ByReadyCmd  = "ready_cmd"
)

// HasReadyCheck reports whether r can become ready: it has ready_on or a ready probe. Such a job is a server: it
// is worth its running process, not a result.
func (r Request) HasReadyCheck() bool {
	return r.ReadyOn != "" || r.ReadyHTTP != "" || r.ReadyTCP != "" || r.ReadyCmd != ""
}

// ReadyNote says in a few words which check made a job ready: "ready_http answered". by is a ReadyBy value; ""
// (a status written by an older daleq, which only had ready_on) reads as ready_on.
func ReadyNote(by string) string {
	switch by {
	case ByReadyHTTP:
		return "ready_http answered"
	case ByReadyTCP:
		return "ready_tcp connected"
	case ByReadyCmd:
		return "ready_cmd exited 0"
	}
	return "ready_on matched"
}
