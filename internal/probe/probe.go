// Package probe holds a job's readiness probes: checks daleq itself polls while a server job runs, for servers whose
// output says nothing reliable (ready_on). An HTTP probe GETs a URL, a TCP probe connects to a port; the supervisor
// adds the command probe, which needs the job's shell and environment.
//
// HTTP and TCP probes reach only this machine (loopback) unless the daemon's config names other hosts: a job
// description is written by an agent or a repository, and must not make daleq a network scanner.
package probe

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Check is one readiness probe. Try makes one attempt and returns nil when the job is ready; it must give up when
// ctx ends, which is at Timeout or when the job is over.
type Check struct {
	Name    string // model.ByReadyHTTP, ByReadyTCP or ByReadyCmd
	Target  string // what it probes, for messages: the URL, the address, the command
	Timeout time.Duration
	Try     func(ctx context.Context) error
}

// Timeouts of one attempt.
const (
	HTTPTimeout = 5 * time.Second
	TCPTimeout  = 3 * time.Second
	CmdTimeout  = 10 * time.Second
)

// Options set how often probes are tried: First after the job starts and between the first rounds, then half as
// long again each round, up to Max.
type Options struct {
	First, Max time.Duration
}

// DefaultOptions for real runs.
func DefaultOptions() Options { return Options{First: 250 * time.Millisecond, Max: 3 * time.Second} }

// Result of polling: the check that passed, or each check's last failure.
type Result struct {
	By   string            // Name of the check that passed; "" when none did before ctx ended
	Last map[string]string // name → the last attempt's error
}

// Poll tries the checks in rounds until one passes or ctx ends. It returns only after its last attempt has ended,
// so nothing it started is left running.
func Poll(ctx context.Context, checks []Check, opt Options) Result {
	res := Result{Last: map[string]string{}}
	if opt.First <= 0 {
		opt = DefaultOptions()
	}
	if opt.Max < opt.First {
		opt.Max = opt.First
	}
	pause := opt.First
	timer := time.NewTimer(pause)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return res
		case <-timer.C:
		}
		for _, c := range checks {
			attempt, cancel := context.WithTimeout(ctx, c.Timeout)
			err := c.Try(attempt)
			cancel()
			if ctx.Err() != nil {
				return res // the job is over: an answer now, good or bad, says nothing
			}
			if err == nil {
				res.By = c.Name
				return res
			}
			res.Last[c.Name] = err.Error()
		}
		if pause = pause * 3 / 2; pause > opt.Max {
			pause = opt.Max
		}
		timer.Reset(pause)
	}
}

// AnyHost in the allowed hosts lets probes reach every host.
const AnyHost = "*"

// Validate checks a request's HTTP and TCP probes ("" = none): well formed, and aimed at this machine or at a host
// in allowed.
func Validate(httpURL, tcpAddr string, allowed []string) error {
	if httpURL != "" {
		if _, _, err := parseHTTP(httpURL, allowed); err != nil {
			return err
		}
	}
	if tcpAddr != "" {
		if _, _, err := parseTCP(tcpAddr, allowed); err != nil {
			return err
		}
	}
	return nil
}

// HTTP is the probe for ready_http: GET rawURL, ready on a 2xx or 3xx status. Redirects are not followed (a 3xx
// is an answer), no proxy is used, and nothing of the body is read.
func HTTP(rawURL string, allowed []string) (Check, error) {
	u, local, err := parseHTTP(rawURL, allowed)
	if err != nil {
		return Check{}, err
	}
	tr := &http.Transport{
		Proxy:             nil, // HTTP_PROXY must not carry a probe of this machine elsewhere
		DialContext:       dialer(local).DialContext,
		DisableKeepAlives: true, // no connection outlives its attempt
		// A dev server's own certificate is the usual case on this machine, and the probe trusts nothing it
		// reads: it only asks whether something answers.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: local},
	}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return Check{Name: "ready_http", Target: rawURL, Timeout: HTTPTimeout, Try: func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", "daleq-ready-probe")
		resp, err := client.Do(req)
		if err != nil {
			return brief(err)
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 399 {
			return fmt.Errorf("answered %d", resp.StatusCode)
		}
		return nil
	}}, nil
}

// TCP is the probe for ready_tcp: ready when a connection to addr (HOST:PORT, or :PORT for this machine) opens.
// Nothing is sent.
func TCP(addr string, allowed []string) (Check, error) {
	target, local, err := parseTCP(addr, allowed)
	if err != nil {
		return Check{}, err
	}
	d := dialer(local)
	return Check{Name: "ready_tcp", Target: addr, Timeout: TCPTimeout, Try: func(ctx context.Context) error {
		conn, err := d.DialContext(ctx, "tcp", target)
		if err != nil {
			return brief(err)
		}
		return conn.Close()
	}}, nil
}

// errNotLocal is what the dialer answers when a name that should be this machine resolved to another one.
var errNotLocal = errors.New("the host does not resolve to this machine (loopback)")

// dialer connects for a probe. With local set, it refuses any address that is not loopback at the moment of
// connecting, whatever the name resolved to.
func dialer(local bool) *net.Dialer {
	d := &net.Dialer{}
	if local {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !ap.Addr().Unmap().IsLoopback() {
				return errNotLocal
			}
			return nil
		}
	}
	return d
}

// parseHTTP reads a ready_http URL. local says the host is admitted as this machine (not by the allowed list).
func parseHTTP(raw string, allowed []string) (u *url.URL, local bool, err error) {
	u, err = url.Parse(raw)
	if err != nil {
		return nil, false, fmt.Errorf("ready_http: %v", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, false, fmt.Errorf("ready_http must be an http:// or https:// URL, e.g. http://localhost:3000/health, not %q", raw)
	}
	if u.User != nil {
		return nil, false, errors.New("ready_http must not carry a user or password")
	}
	if p := u.Port(); p != "" {
		if err := checkPort(p); err != nil {
			return nil, false, fmt.Errorf("ready_http: %v", err)
		}
	}
	local, err = admit("ready_http", u.Hostname(), allowed)
	return u, local, err
}

// parseTCP reads a ready_tcp address and returns the address to dial.
func parseTCP(addr string, allowed []string) (target string, local bool, err error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false, fmt.Errorf("ready_tcp must be HOST:PORT, e.g. localhost:5432, not %q", addr)
	}
	if err := checkPort(port); err != nil {
		return "", false, fmt.Errorf("ready_tcp: %v", err)
	}
	if host == "" {
		host = "localhost"
	}
	local, err = admit("ready_tcp", host, allowed)
	return net.JoinHostPort(host, port), local, err
}

func checkPort(p string) error {
	if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("port %q is not a number from 1 to 65535", p)
	}
	return nil
}

// admit decides whether a probe may reach host: this machine always (local), another host only when the daemon's
// ready_hosts names it.
func admit(key, host string, allowed []string) (local bool, err error) {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" && (a == AnyHost || a == h) {
			return false, nil
		}
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true, nil
	}
	if ip, perr := netip.ParseAddr(h); perr == nil && ip.Unmap().IsLoopback() {
		return true, nil
	}
	return false, fmt.Errorf("%s may only reach this machine (localhost, 127.0.0.1, ::1), not %q: a job must not probe "+
		"the network. To allow a host, name it in ready_hosts in daleq's config.json, or use ready_cmd", key, host)
}

// brief drops the wrapping of a network error ("Get \"http://…\": dial tcp 127.0.0.1:1: connect: connection
// refused" → "connection refused"), which only repeats the target.
func brief(err error) error {
	if errors.Is(err, errNotLocal) {
		return errNotLocal
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("no answer in time")
	}
	var sys syscall.Errno
	if errors.As(err, &sys) {
		return sys
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
