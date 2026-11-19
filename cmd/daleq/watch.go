package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/watch"
)

// watchListLimit is how many finished jobs each poll asks for besides the active ones: enough to catch jobs that
// were submitted and ended between two polls, on a daemon several sessions use at once.
const watchListLimit = 20

// watchSource reads the daemon for a watcher. It never starts one, and never renews a lease: a watcher runs for a
// whole session and would keep a forgotten lease alive for as long.
type watchSource struct{ cl client.Client }

func (s watchSource) List() ([]model.View, error) {
	res, err := s.cl.Call(server.Request{Op: server.OpList, Limit: watchListLimit})
	return res.Jobs, err
}

func (s watchSource) Status(id string) (model.View, bool, error) {
	res, err := s.cl.Call(server.Request{Op: server.OpStatus, Ref: id})
	var answered *client.Error
	switch {
	case errors.As(err, &answered) && answered.Code == "not_found":
		return model.View{}, false, nil
	case err != nil:
		return model.View{}, false, err
	case res.Job == nil:
		return model.View{}, false, errors.New("status: empty answer")
	}
	return *res.Job, true, nil
}

// watchScope is whose jobs `daleq watch` reports. A Claude Code plugin monitor is started in the session's
// working directory; whether it is given the session's id is not documented, so auto uses both: the id when the
// environment has one, and the checkout around the working directory.
func watchScope(mode, session, dir string) (*watch.Scope, error) {
	if session == "" {
		session = client.SessionID()
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	switch mode {
	case "auto":
		return watch.ScopeFor(session, dir), nil
	case "session":
		if session == "" {
			return nil, usageError{"daleq watch --scope session: no session id (CLAUDE_CODE_SESSION_ID is not set here); pass --session ID"}
		}
		return watch.ScopeFor(session, ""), nil
	case "dir":
		return watch.ScopeFor("", dir), nil
	case "all":
		return &watch.Scope{All: true}, nil
	}
	return nil, usageError{"--scope wants auto, session, dir or all, got " + mode}
}

func watchCmd(cl client.Client, args []string, stdout, stderr io.Writer) (int, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return watchUntil(ctx, cl, args, stdout, stderr)
}

// watchUntil is `daleq watch`, running until ctx is done.
func watchUntil(ctx context.Context, cl client.Client, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	mode := fs.String("scope", "auto", "")
	session := fs.String("session", "", "")
	dir := fs.String("cwd", "", "")
	every := fs.Float64("every", 2, "")
	waited := fs.Bool("waited", false, "")
	verbose := fs.Bool("verbose", false, "")
	fs.BoolVar(verbose, "v", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return 64, err
	}
	if len(pos) > 0 {
		return 64, usageError{"usage: daleq watch [--scope auto|session|dir|all] [--session ID] [--cwd DIR] [--every SEC] [--waited] [-v]"}
	}
	scope, err := watchScope(*mode, *session, *dir)
	if err != nil {
		return 64, err
	}
	interval := time.Duration(*every * float64(time.Second))
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	cl.AutoStart = false                       // watching must not start a daemon
	cl.Leases = func() []string { return nil } // nor hold a lease
	w := &watch.Watcher{Scope: scope, Source: watchSource{cl}, Out: stdout, Started: time.Now(), Waited: *waited}
	if *verbose {
		// Only on request: a monitor's reader may take every line the process prints as an event.
		w.Logf = func(format string, a ...any) { fmt.Fprintf(stderr, "daleq watch: "+format+"\n", a...) }
		w.Logf("reporting %s, asking every %s", scope.Describe(), interval)
	}
	if os.Getenv("DALEQ_WATCH") == "off" {
		// Off, but still there: a monitor that exits may be reported to the session as ended, every time.
		if w.Logf != nil {
			w.Logf("DALEQ_WATCH=off: reporting nothing")
		}
		<-ctx.Done()
		return 0, nil
	}
	if err := w.Run(ctx, interval); err != nil {
		return 4, err
	}
	return 0, nil
}
