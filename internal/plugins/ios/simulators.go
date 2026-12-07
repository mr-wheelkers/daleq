package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// OwnedPrefix: the plugin only ever boots, erases, clones or deletes simulators with this name prefix.
const OwnedPrefix = "daleq-"

// prefix is the name prefix of the pool's simulators: daleq- for the sim pool (as before there were several),
// daleq-<pool>- for the others. Not simq-: simq runs its own simulators under that prefix on the same Mac.
func (p SimPool) prefix() string {
	if p.Pool == "" || p.Pool == "sim" {
		return OwnedPrefix
	}
	return OwnedPrefix + p.Pool + "-"
}

// GoldenName is the simulator the pool's workers are cloned from: daleq-golden, daleq-watch-golden…
func (p SimPool) GoldenName() string { return p.prefix() + "golden" }

// WorkerName is the simulator of pool slot i: daleq-1, daleq-watch-1…
func (p SimPool) WorkerName(i int) string { return p.prefix() + strconv.Itoa(i) }

// Device is a simulator as simctl lists it.
type Device struct {
	Name    string
	UDID    string
	State   string
	Runtime string
}

// Booted reports whether simctl says it is booted.
func (d Device) Booted() bool { return d.State == "Booted" }

// Runtime is an installed simulator runtime.
type Runtime struct {
	Identifier string
	Version    string
	Supported  []string // identifiers of the device types it runs
}

// runner runs a command and returns its exit code and output; in jobs it is env.Exec (watched).
type runner func(argv []string, timeout time.Duration) (int, string)

func envRunner(ctx context.Context, env plugin.Env) runner {
	return func(argv []string, timeout time.Duration) (int, string) {
		r := env.Exec(ctx, argv, plugin.ExecOptions{Timeout: timeout, Capture: true, Quiet: true, IdleTimeout: timeout + time.Minute})
		code := r.ExitCode
		if r.TimedOut || r.IdleKilled || r.Cancelled {
			code = -1
		}
		return code, r.Output
	}
}

// Simctl is `xcrun simctl`, refusing to touch simulators it does not own.
type Simctl struct {
	Xcrun string
	run   runner
}

var errNotOwned = errors.New("refusing to touch a simulator not named " + OwnedPrefix + "*")

func (s Simctl) simctl(timeout time.Duration, args ...string) (int, string) {
	return s.run(append([]string{s.Xcrun, "simctl"}, args...), timeout)
}

func (s Simctl) list(what string, v any) error {
	code, out := s.simctl(2*time.Minute, "list", what, "-j")
	if code != 0 {
		return fmt.Errorf("simctl list %s failed (exit %d): %.300s", what, code, out)
	}
	if i := strings.IndexByte(out, '{'); i > 0 {
		out = out[i:]
	}
	return json.Unmarshal([]byte(out), v)
}

// Devices lists all simulators.
func (s Simctl) Devices() ([]Device, error) {
	var raw struct {
		Devices map[string][]struct {
			Name  string `json:"name"`
			UDID  string `json:"udid"`
			State string `json:"state"`
		} `json:"devices"`
	}
	if err := s.list("devices", &raw); err != nil {
		return nil, err
	}
	var out []Device
	for rt, list := range raw.Devices {
		for _, d := range list {
			out = append(out, Device{Name: d.Name, UDID: d.UDID, State: d.State, Runtime: rt})
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// Runtimes lists the available runtimes of a platform ("iOS", "watchOS").
func (s Simctl) Runtimes(platform string) ([]Runtime, error) {
	var raw struct {
		Runtimes []struct {
			Identifier  string `json:"identifier"`
			Version     string `json:"version"`
			IsAvailable *bool  `json:"isAvailable"`
			Supported   []struct {
				Identifier string `json:"identifier"`
			} `json:"supportedDeviceTypes"`
		} `json:"runtimes"`
	}
	if err := s.list("runtimes", &raw); err != nil {
		return nil, err
	}
	var out []Runtime
	for _, r := range raw.Runtimes {
		if (r.IsAvailable == nil || *r.IsAvailable) && strings.Contains(r.Identifier, ".SimRuntime."+platform+"-") {
			rt := Runtime{Identifier: r.Identifier, Version: r.Version}
			for _, t := range r.Supported {
				rt.Supported = append(rt.Supported, t.Identifier)
			}
			out = append(out, rt)
		}
	}
	return out, nil
}

// DeviceType returns the identifier of a device model ("iPhone 17"). With no name it picks the newest model of
// the family ("Apple Watch") that the runtime runs: simctl lists device types newest first within a family.
func (s Simctl) DeviceType(name, family string, rt Runtime) (string, error) {
	var raw struct {
		Types []struct {
			Name       string `json:"name"`
			Identifier string `json:"identifier"`
			Family     string `json:"productFamily"`
		} `json:"devicetypes"`
	}
	if err := s.list("devicetypes", &raw); err != nil {
		return "", err
	}
	for _, t := range raw.Types {
		if name != "" && strings.EqualFold(t.Name, name) {
			return t.Identifier, nil
		}
		if name == "" && t.Family == family && (len(rt.Supported) == 0 || slices.Contains(rt.Supported, t.Identifier)) {
			return t.Identifier, nil
		}
	}
	if name == "" {
		return "", fmt.Errorf("no %s device type for runtime %s", family, rt.Version)
	}
	return "", fmt.Errorf("unknown device model %q", name)
}

func owned(name string) error {
	if !strings.HasPrefix(name, OwnedPrefix) {
		return fmt.Errorf("%w: %s", errNotOwned, name)
	}
	return nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (s Simctl) Create(name, deviceType, runtime string) (string, error) {
	if err := owned(name); err != nil {
		return "", err
	}
	code, out := s.simctl(2*time.Minute, "create", name, deviceType, runtime)
	if code != 0 || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("simctl create %s: %s", name, out)
	}
	return lastLine(out), nil
}

func (s Simctl) Clone(d Device, name string) (string, error) {
	if err := owned(d.Name); err != nil {
		return "", err
	}
	if err := owned(name); err != nil {
		return "", err
	}
	code, out := s.simctl(5*time.Minute, "clone", d.UDID, name)
	if code != 0 || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("simctl clone %s %s: %s", d.Name, name, out)
	}
	return lastLine(out), nil
}

// Boot boots d (if needed) and waits until it has finished booting.
func (s Simctl) Boot(d Device, timeout time.Duration) error {
	if err := owned(d.Name); err != nil {
		return err
	}
	if !d.Booted() {
		if code, out := s.simctl(timeout, "boot", d.UDID); code != 0 && !strings.Contains(out, "current state: Booted") {
			return fmt.Errorf("simctl boot %s: %.300s", d.Name, out)
		}
	}
	if code, out := s.simctl(timeout, "bootstatus", d.UDID, "-b"); code != 0 {
		return fmt.Errorf("simctl bootstatus %s: exit %d %.300s", d.Name, code, out)
	}
	return nil
}

func (s Simctl) Shutdown(d Device) {
	if owned(d.Name) == nil {
		s.simctl(2*time.Minute, "shutdown", d.UDID)
	}
}

func (s Simctl) Erase(d Device) error {
	if err := owned(d.Name); err != nil {
		return err
	}
	s.Shutdown(d)
	if code, out := s.simctl(3*time.Minute, "erase", d.UDID); code != 0 {
		return fmt.Errorf("simctl erase %s: %s", d.Name, out)
	}
	return nil
}

func (s Simctl) Delete(d Device) error {
	if err := owned(d.Name); err != nil {
		return err
	}
	s.Shutdown(d)
	if code, out := s.simctl(3*time.Minute, "delete", d.UDID); code != 0 {
		return fmt.Errorf("simctl delete %s: %s", d.Name, out)
	}
	return nil
}

// SimPool is the golden simulator and the clones made from it, one per pool slot.
type SimPool struct {
	Simctl                    Simctl
	Pool                      string // the daleq pool: sim, ipad, watch…
	Family                    string // simctl product family: iPhone, iPad, Apple Watch
	Platform                  string // runtime platform: iOS, watchOS
	Destination               string // xcodebuild destination platform: "iOS Simulator"
	Model                     string // "" = the newest of the family
	Runtime                   string // "" = newest installed
	Home                      string // plugin state: locks, warm markers
	Fake                      bool   // no simulators at all (tests): every slot is "booted"
	AllowCoreSimulatorRestart bool
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func (p SimPool) platform() string {
	if p.Platform == "" {
		return "iOS"
	}
	return p.Platform
}

// ResolveRuntime picks the configured runtime, or the newest installed one.
func (p SimPool) ResolveRuntime() (Runtime, error) {
	all, err := p.Simctl.Runtimes(p.platform())
	if err != nil {
		return Runtime{}, err
	}
	if p.Runtime != "" {
		var have []string
		for _, r := range all {
			if r.Version == p.Runtime || strings.HasPrefix(r.Version, p.Runtime+".") {
				return r, nil
			}
			have = append(have, r.Version)
		}
		return Runtime{}, fmt.Errorf("%s runtime %s is not installed (have: %s)", p.platform(), p.Runtime, strings.Join(have, ", "))
	}
	if len(all) == 0 {
		return Runtime{}, fmt.Errorf("no %s simulator runtime installed (Xcode > Settings > Components)", p.platform())
	}
	sort.Slice(all, func(a, b int) bool { return versionLess(all[a].Version, all[b].Version) })
	return all[len(all)-1], nil
}

func (p SimPool) find(name string, rt Runtime) (*Device, error) {
	ds, err := p.Simctl.Devices()
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		if d.Name == name && d.Runtime == rt.Identifier {
			d := d
			return &d, nil
		}
	}
	return nil, nil
}

// withLock serialises creating and cloning across supervisors (two jobs starting together would both create
// a golden device).
func (p SimPool) withLock(body func() error) error {
	if err := os.MkdirAll(p.Home, 0o755); err != nil {
		return err
	}
	path := filepath.Join(p.Home, "simulators.lock")
	deadline := time.Now().Add(20 * time.Minute)
	for {
		release, err := proc.HoldLock(path)
		if err == nil {
			defer release()
			return body()
		}
		if !errors.Is(err, proc.ErrLocked) || time.Now().After(deadline) {
			return fmt.Errorf("simulator pool lock: %w", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// golden returns the golden device, creating it and running its slow first boot once.
func (p SimPool) golden(env plugin.Env, rt Runtime) (Device, error) {
	golden := p.GoldenName()
	g, err := p.find(golden, rt)
	if err != nil {
		return Device{}, err
	}
	if g == nil {
		family := p.Family
		if family == "" {
			family = "iPhone"
		}
		typ, err := p.Simctl.DeviceType(p.Model, family, rt)
		if err != nil {
			return Device{}, err
		}
		udid, err := p.Simctl.Create(golden, typ, rt.Identifier)
		if err != nil {
			return Device{}, err
		}
		env.Logf("created %s %s %s %s (%s)", golden, typ, p.platform(), rt.Version, udid)
		if g, err = p.find(golden, rt); err != nil || g == nil {
			return Device{}, fmt.Errorf("created %s is not listed: %v", golden, err)
		}
	}
	marker := filepath.Join(p.Home, "golden-"+g.UDID+".warm")
	if _, err := os.Stat(marker); err != nil {
		// A new device's first boot runs a data migration that can take minutes; clones of a warm golden skip it.
		env.Phase("first boot of " + golden + " (data migration, can take minutes)")
		if err := p.Simctl.Boot(*g, 20*time.Minute); err != nil {
			return Device{}, err
		}
		p.Simctl.Shutdown(*g)
		_ = os.WriteFile(marker, nil, 0o644)
	}
	return *g, nil
}

// ensure returns slot i's simulator, cloned from golden if missing.
func (p SimPool) ensure(env plugin.Env, i int, rt Runtime) (Device, error) {
	if d, err := p.find(p.WorkerName(i), rt); err != nil || d != nil {
		if d == nil {
			return Device{}, err
		}
		return *d, nil
	}
	var out Device
	err := p.withLock(func() error {
		if d, err := p.find(p.WorkerName(i), rt); err != nil || d != nil {
			if d != nil {
				out = *d
			}
			return err
		}
		g, err := p.golden(env, rt)
		if err != nil {
			return err
		}
		udid, err := p.Simctl.Clone(g, p.WorkerName(i))
		if err != nil {
			return err
		}
		env.Logf("cloned %s from %s (%s)", p.WorkerName(i), p.GoldenName(), udid)
		d, err := p.find(p.WorkerName(i), rt)
		if err != nil || d == nil {
			return fmt.Errorf("clone %s is not listed: %v", p.WorkerName(i), err)
		}
		out = *d
		return nil
	})
	return out, err
}

// Park shuts slot i's simulator down, if it exists and is up: the pool's group needs the room.
func (p SimPool) Park(i int) error {
	if p.Fake {
		return nil
	}
	rt, err := p.ResolveRuntime()
	if err != nil {
		return err
	}
	if d, err := p.find(p.WorkerName(i), rt); err != nil {
		return err
	} else if d != nil && d.State != "Shutdown" {
		p.Simctl.Shutdown(*d)
	}
	return nil
}

// BootHealthy boots slot i's simulator, escalating from startLevel: 0 boot, 1 reboot, 2 erase, 3 delete and
// re-clone from golden, 4 restart CoreSimulatorService (only when allowed). It returns the booted device and
// the healing it did.
func (p SimPool) BootHealthy(env plugin.Env, i, startLevel int) (Device, []string, error) {
	if p.Fake {
		notes := []string(nil)
		if startLevel > 0 {
			notes = []string{"fake heal"}
		}
		return Device{Name: p.WorkerName(i), UDID: "FAKE-" + strconv.Itoa(i), State: "Booted", Runtime: "fake"}, notes, nil
	}
	rt, err := p.ResolveRuntime()
	if err != nil {
		return Device{}, nil, err
	}
	maxLevel := 3
	if p.AllowCoreSimulatorRestart {
		maxLevel = 4
	}
	var notes []string
	var last error
	for level := startLevel; level <= maxLevel; level++ {
		cur, _ := p.find(p.WorkerName(i), rt)
		switch level {
		case 1:
			notes = append(notes, "rebooted simulator")
			if cur != nil {
				p.Simctl.Shutdown(*cur)
			}
		case 2:
			notes = append(notes, "erased simulator")
			if cur != nil {
				if err := p.Simctl.Erase(*cur); err != nil {
					last = err
					continue
				}
			}
		case 3:
			notes = append(notes, "re-cloned simulator from golden")
			if cur != nil {
				if err := p.Simctl.Delete(*cur); err != nil {
					last = err
					continue
				}
			}
		case 4:
			notes = append(notes, "restarted CoreSimulatorService")
			env.Exec(context.Background(), []string{"/usr/bin/killall", "-9", "com.apple.CoreSimulator.CoreSimulatorService"}, plugin.ExecOptions{Timeout: time.Minute})
			time.Sleep(5 * time.Second)
		}
		d, err := p.ensure(env, i, rt)
		if err != nil {
			last = err
			continue
		}
		timeout := 5 * time.Minute
		if level == 0 {
			timeout = 10 * time.Minute
		}
		if err := p.Simctl.Boot(d, timeout); err != nil {
			last = err
			env.Logf("simulator %s level %d: %v", p.WorkerName(i), level, err)
			continue
		}
		if b, err := p.find(p.WorkerName(i), rt); err == nil && b != nil && b.Booted() {
			return *b, notes, nil
		}
		last = fmt.Errorf("%s not booted after boot", p.WorkerName(i))
	}
	return Device{}, notes, fmt.Errorf("simulator %s would not boot: %v", p.WorkerName(i), last)
}
