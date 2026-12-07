//go:build !windows

package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Config is the plugin's section of daleq's config.json: "plugins": {"ios": {...}}.
type Config struct {
	// MaxDevices is how many simulators of all the plugin's pools may be up at once on this machine; default 3
	// (an M4 MacBook Air). A pool's devices stay up after use and are shut down when another pool needs the room.
	MaxDevices int `json:"max_devices,omitempty"`
	// Pools are the simulator pools by name; default sim (iPhone), ipad and watch, each up to MaxDevices deep.
	Pools map[string]PoolConfig `json:"pools,omitempty"`
	// Workers, Model and Runtime set the sim pool when Pools does not (the settings before there were several).
	Workers                   int    `json:"workers,omitempty"`
	Model                     string `json:"model,omitempty"`
	Runtime                   string `json:"runtime,omitempty"`
	Xcodebuild                string `json:"xcodebuild,omitempty"`
	Xcrun                     string `json:"xcrun,omitempty"`
	Home                      string `json:"home,omitempty"` // DerivedData, locks; default <daleq home>/ios
	MaxConcurrentBuilds       int    `json:"max_concurrent_builds,omitempty"`
	AllowCoreSimulatorRestart bool   `json:"allow_core_simulator_restart,omitempty"`
	FakeSimulators            bool   `json:"fake_simulators,omitempty"` // tests: no simctl at all
}

// PoolConfig is one simulator pool.
type PoolConfig struct {
	Kind    string `json:"kind,omitempty"`    // iphone, ipad or watch; default from the pool's name (sim = iphone)
	Model   string `json:"model,omitempty"`   // device type, e.g. "iPhone 17"; default the newest of its kind
	Runtime string `json:"runtime,omitempty"` // e.g. "26.5"; default the newest installed for its platform
	Size    int    `json:"size,omitempty"`    // simulators in the pool; default MaxDevices
}

// kinds: a pool kind's simctl product family, runtime platform and xcodebuild destination platform.
var kinds = map[string]struct{ Family, Platform, Destination string }{
	"iphone": {"iPhone", "iOS", "iOS Simulator"},
	"ipad":   {"iPad", "iOS", "iOS Simulator"},
	"watch":  {"Apple Watch", "watchOS", "watchOS Simulator"},
}

// DefaultMaxDevices: simulators up at once on a machine that sets no max_devices.
const DefaultMaxDevices = 3

func readConfig(raw json.RawMessage) Config {
	var c Config
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &c)
	}
	if c.MaxDevices <= 0 {
		c.MaxDevices = DefaultMaxDevices
	}
	if c.Xcodebuild == "" {
		c.Xcodebuild = "/usr/bin/xcodebuild"
	}
	if c.Xcrun == "" {
		c.Xcrun = "/usr/bin/xcrun"
	}
	if c.Home == "" {
		c.Home = filepath.Join(store.DefaultRoot(), "ios")
	}
	if c.MaxConcurrentBuilds <= 0 {
		c.MaxConcurrentBuilds = 1
	}
	return c
}

// pools resolves the configured pools: names, kinds and sizes filled in.
func (c Config) pools() (map[string]PoolConfig, error) {
	in := c.Pools
	if len(in) == 0 {
		sim := PoolConfig{Model: c.Model, Runtime: c.Runtime, Size: c.Workers}
		in = map[string]PoolConfig{"sim": sim, "ipad": {}, "watch": {}}
	}
	out := map[string]PoolConfig{}
	for name, pc := range in {
		if pc.Kind == "" {
			switch name {
			case "sim", "iphone":
				pc.Kind = "iphone"
			case "ipad", "watch":
				pc.Kind = name
			default:
				return nil, fmt.Errorf("pool %q: set its kind (iphone, ipad or watch)", name)
			}
		}
		if _, ok := kinds[pc.Kind]; !ok {
			return nil, fmt.Errorf("pool %q: kind is iphone, ipad or watch, not %q", name, pc.Kind)
		}
		if pc.Size <= 0 {
			pc.Size = c.MaxDevices
		}
		out[name] = pc
	}
	return out, nil
}

// simPool is the pool of a name, with this plugin's tools. ctx and env run its simctl calls as watched steps.
func (c Config) simPool(name string, ctx context.Context, env plugin.Env) (SimPool, error) {
	pools, err := c.pools()
	if err != nil {
		return SimPool{}, err
	}
	pc, ok := pools[name]
	if !ok {
		names := make([]string, 0, len(pools))
		for n := range pools {
			names = append(names, n)
		}
		sort.Strings(names)
		return SimPool{}, fmt.Errorf("no simulator pool %q (have: %s)", name, strings.Join(names, ", "))
	}
	k := kinds[pc.Kind]
	return SimPool{Simctl: Simctl{Xcrun: c.Xcrun, run: envRunner(ctx, env)}, Pool: name, Family: k.Family, Platform: k.Platform,
		Destination: k.Destination, Model: pc.Model, Runtime: pc.Runtime, Home: c.Home, Fake: c.FakeSimulators,
		AllowCoreSimulatorRestart: c.AllowCoreSimulatorRestart}, nil
}

// Args are an iOS test job's arguments (as `simq submit` flags).
type Args struct {
	Dir          string   `json:"dir,omitempty"` // project directory; default the job's cwd
	Scheme       string   `json:"scheme,omitempty"`
	Project      string   `json:"project,omitempty"`
	Workspace    string   `json:"workspace,omitempty"`
	TestPlan     string   `json:"test_plan,omitempty"`
	Kind         TestKind `json:"kind,omitempty"` // all, unit, ui
	Only         []string `json:"only,omitempty"`
	Skip         []string `json:"skip,omitempty"`
	Pool         string   `json:"pool,omitempty"`          // simulator pool to test on: sim (default), ipad, watch…
	TimeoutSec   int      `json:"timeout,omitempty"`       // test run wall clock; default 1800
	BuildTimeout int      `json:"build_timeout,omitempty"` // default 1800
	TestTimeout  int      `json:"test_timeout,omitempty"`  // per test, handed to XCTest; default 600
	IdleTimeout  *int     `json:"idle_timeout,omitempty"`  // xcodebuild silent this long = hung; default max(900, test_timeout+300)

	// Filled in by Prepare.
	Project_ *ProjectConfig `json:"resolved,omitempty"`
}

func (a Args) idle() time.Duration {
	if a.IdleTimeout != nil {
		return time.Duration(*a.IdleTimeout) * time.Second
	}
	t := a.TestTimeout + 300
	if t < 900 {
		t = 900
	}
	return time.Duration(t) * time.Second
}

// Plugin is the iOS simulator test plugin.
type Plugin struct{}

func init() { plugin.Register(Plugin{}) }

func (Plugin) Name() string { return "ios" }

func (Plugin) Pools(raw json.RawMessage) ([]plugin.PoolSpec, error) {
	c := readConfig(raw)
	if runtime.GOOS != "darwin" && !c.FakeSimulators {
		return nil, nil // no simulators off macOS
	}
	pools, err := c.pools()
	if err != nil {
		return nil, err
	}
	var specs []plugin.PoolSpec
	for name, pc := range pools {
		// Slots are named after their simulators (daleq-N, daleq-watch-N), so jobs and agent leases get a device
		// simctl knows.
		p := SimPool{Pool: name}
		ids := make([]string, pc.Size)
		for i := range ids {
			ids[i] = p.WorkerName(i + 1)
		}
		specs = append(specs, plugin.PoolSpec{Name: name, Size: pc.Size, IDs: ids, Group: "simulators", GroupMax: c.MaxDevices})
	}
	sort.Slice(specs, func(a, b int) bool { return specs[a].Name < specs[b].Name })
	return specs, nil
}

func (Plugin) Prepare(_ context.Context, r plugin.PrepareRequest) (plugin.Prepared, error) {
	var a Args
	if len(r.Args) > 0 {
		if err := json.Unmarshal(r.Args, &a); err != nil {
			return plugin.Prepared{}, fmt.Errorf("ios args: %v", err)
		}
	}
	dir := a.Dir
	if dir == "" {
		dir = r.Cwd
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.Cwd, dir)
	}
	cfg, err := LoadProject(dir)
	if err != nil {
		return plugin.Prepared{}, err
	}
	if a.Scheme != "" {
		cfg.Scheme = a.Scheme
	}
	if a.Project != "" {
		cfg.Project, cfg.Workspace = a.Project, ""
	}
	if a.Workspace != "" {
		cfg.Workspace, cfg.Project = a.Workspace, ""
	}
	if a.TestPlan != "" {
		cfg.TestPlan = a.TestPlan
	}
	switch a.Kind {
	case "":
		a.Kind = AllTests
	case AllTests, UnitTests, UITests:
	default:
		return plugin.Prepared{}, fmt.Errorf("kind is all, unit or ui, not %q", a.Kind)
	}
	if len(a.Only) == 0 {
		a.Skip = append(a.Skip, cfg.Skip...) // default skips apply only when no tests were picked
	}
	def := func(v *int, cfgV, d int) {
		if *v <= 0 {
			*v = cfgV
		}
		if *v <= 0 {
			*v = d
		}
	}
	def(&a.TimeoutSec, cfg.Timeout, 1800)
	def(&a.BuildTimeout, cfg.BuildTimeout, 1800)
	def(&a.TestTimeout, cfg.TestTimeout, 600)
	if a.IdleTimeout == nil {
		a.IdleTimeout = cfg.IdleTimeout
	}
	if a.Pool == "" {
		a.Pool = "sim"
	}
	if pools, err := readConfig(r.Config).pools(); err != nil {
		return plugin.Prepared{}, err
	} else if _, ok := pools[a.Pool]; !ok {
		return plugin.Prepared{}, fmt.Errorf("no simulator pool %q (daleq pools lists them)", a.Pool)
	}
	a.Dir = dir
	a.Project_ = &cfg
	out, _ := json.Marshal(a)
	// The job's wall clock: a build, two test attempts and a simulator heal.
	total := a.BuildTimeout + 2*a.TimeoutSec + 900
	prep := plugin.Prepared{Args: out, Resources: map[string]int{a.Pool: 1}, Weight: 2, TimeoutSec: total}
	if !readConfig(r.Config).FakeSimulators { // stand-in tools (tests, CI) run anywhere; real ones only on a Mac
		prep.OS, prep.Needs = "darwin", []string{"ios-sim"}
	}
	return prep, nil
}

// fileLock is an advisory flock taken by polling, so waiting for it stays cancellable and bounded.
type fileLock struct{ f *os.File }

func lockFile(ctx context.Context, env plugin.Env, path string, shared bool) (*fileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			return &fileLock{f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		if env.Cancelled() || ctx.Err() != nil {
			f.Close()
			return nil, errors.New("cancelled or out of time while waiting for " + filepath.Base(path))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (l *fileLock) unlock() {
	if l != nil && l.f != nil {
		_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		l.f.Close()
		l.f = nil
	}
}

// Heal repairs a dirty slot (reboot, then erase, re-clone…), brings an unused one up, or shuts an idle one down.
func (p Plugin) Heal(ctx context.Context, env plugin.Env, s plugin.Slot) error {
	pool, err := readConfig(env.Config()).simPool(s.PoolName(), ctx, env)
	if err != nil {
		return err
	}
	name := pool.WorkerName(s.Index)
	switch s.Mode {
	case plugin.SlotPark:
		env.Phase("shutting down " + name)
		return pool.Park(s.Index)
	case plugin.SlotWarm:
		env.Phase("booting " + name)
	default:
		env.Phase("healing " + name)
	}
	level := 1
	if s.Mode == plugin.SlotWarm {
		level = 0
	}
	_, notes, err := pool.BootHealthy(env, s.Index, level)
	if len(notes) > 0 {
		env.Logf("heal %s: %s", name, strings.Join(notes, "; "))
	}
	return err
}

// stamp is recorded next to a DerivedData directory: what it was built from.
type stamp struct {
	Key       string    `json:"key"`
	XCTestRun string    `json:"xctestrun"`
	BuiltAt   time.Time `json:"built_at"`
}

func derivedKey(c *ProjectConfig) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, c.Scheme)
	return safe + "-" + sha(strings.Join([]string{c.Workdir, c.Project, c.Workspace, c.Scheme}, "\n"))[:12]
}

func containerArgs(c *ProjectConfig) []string {
	var a []string
	if c.Workspace != "" {
		a = append(a, "-workspace", c.Workspace)
	} else if c.Project != "" {
		a = append(a, "-project", c.Project)
	}
	a = append(a, "-scheme", c.Scheme)
	if c.TestPlan != "" {
		a = append(a, "-testPlan", c.TestPlan)
	}
	if c.Configuration != "" {
		a = append(a, "-configuration", c.Configuration)
	}
	return a
}

func newestXCTestRun(dir, testPlan string) string {
	entries, _ := os.ReadDir(dir)
	var best string
	var bestT time.Time
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".xctestrun") || (testPlan != "" && !strings.Contains(n, "_"+testPlan+"_")) {
			continue
		}
		if fi, err := e.Info(); err == nil && (best == "" || fi.ModTime().After(bestT)) {
			best, bestT = filepath.Join(dir, n), fi.ModTime()
		}
	}
	return best
}

func tail(path string, n int) string {
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Run builds (unless the products are current) and tests on the job's simulator.
func (p Plugin) Run(ctx context.Context, env plugin.Env, job plugin.Job) plugin.Result {
	started := time.Now()
	c := readConfig(env.Config())
	var a Args
	if err := json.Unmarshal(job.Args, &a); err != nil || a.Project_ == nil {
		return plugin.Result{Status: plugin.Infra, Summary: "bad job arguments (not prepared?)"}
	}
	cfg := a.Project_
	if len(job.Slots) != 1 {
		return plugin.Result{Status: plugin.Infra, Summary: "an iOS job needs exactly one simulator slot"}
	}
	idx := job.Slots[0].Index
	timings := map[string]float64{}
	artifacts := map[string]string{"dir": job.Dir}
	var notes []string
	res := func(st plugin.Status, summary string) plugin.Result {
		timings["total"] = time.Since(started).Seconds()
		if len(notes) > 0 {
			summary += " (" + strings.Join(notes, "; ") + ")"
		}
		return plugin.Result{Status: st, Summary: summary, Timings: timings, Artifacts: artifacts}
	}
	runCounted := func(phase string, argv []string, timeout time.Duration, capture bool, onLine func(string)) plugin.ExecResult {
		if phase != "" {
			env.Phase(phase)
		}
		return env.Exec(ctx, argv, plugin.ExecOptions{Dir: cfg.Workdir, Timeout: timeout, IdleTimeout: a.idle(), Capture: capture, OnLine: onLine})
	}
	run := func(phase string, argv []string, timeout time.Duration, capture bool) plugin.ExecResult {
		return runCounted(phase, argv, timeout, capture, nil)
	}
	stopped := func(r plugin.ExecResult, what string) (plugin.Result, bool) {
		switch {
		case r.Cancelled:
			return res(plugin.Cancelled, "cancelled during "+what), true
		case r.IdleKilled:
			return res(plugin.Timeout, fmt.Sprintf("%s printed nothing for %s; killed as hung", what, a.idle())), true
		case r.TimedOut:
			return res(plugin.Timeout, what+" timed out"), true
		}
		return plugin.Result{}, false
	}

	pool, err := c.simPool(job.Slots[0].PoolName(), ctx, env)
	if err != nil {
		return res(plugin.Infra, err.Error())
	}
	env.Phase("booting simulator")
	t0 := time.Now()
	dev, healed, err := pool.BootHealthy(env, idx, 0)
	notes = append(notes, healed...)
	if err != nil {
		return res(plugin.Infra, err.Error())
	}
	timings["boot"] = time.Since(t0).Seconds()

	xc := env.Exec(ctx, []string{c.Xcodebuild, "-version"}, plugin.ExecOptions{Timeout: time.Minute, Capture: true, Quiet: true})
	xcodeBuild := "?"
	for _, l := range strings.Split(xc.Output, "\n") {
		if strings.HasPrefix(l, "Build version ") {
			xcodeBuild = strings.TrimPrefix(l, "Build version ")
		}
	}
	ddName := derivedKey(cfg)
	if pool.platform() != "iOS" { // watchOS products are their own build; iPhone and iPad share one
		ddName += "-" + pool.platform()
	}
	dd := filepath.Join(c.Home, "DerivedData", ddName)
	stampPath := filepath.Join(dd, "daleq-stamp.json")
	products := filepath.Join(dd, "Build", "Products")
	key := func(fp string) string {
		return sha(strings.Join([]string{fp, xcodeBuild, dev.Runtime, cfg.Scheme, cfg.TestPlan, cfg.Configuration,
			cfg.Project, cfg.Workspace, strings.Join(cfg.BuildArgs, "\x01")}, "\n"))
	}
	current := func(k string) string {
		var s stamp
		if store.ReadJSON(stampPath, &s) != nil || s.Key != k {
			return ""
		}
		if _, err := os.Stat(s.XCTestRun); err != nil {
			return ""
		}
		return s.XCTestRun
	}
	// Tests run from a copy of the products (an APFS clone on macOS: instant), so the project lock is held only
	// to check, build and copy, and a rebuild for another tree does not wait out a long test run.
	clone := filepath.Join(job.Dir, "Products")
	cloneProducts := func(xctestrun string) string {
		os.RemoveAll(clone)
		flag := "-R"
		if runtime.GOOS == "darwin" {
			flag = "-cR"
		}
		if r := run("", []string{"/bin/cp", flag, products, clone}, 10*time.Minute, false); !r.OK() {
			return ""
		}
		return filepath.Join(clone, filepath.Base(xctestrun))
	}
	defer os.RemoveAll(clone)

	env.Phase("waiting for build lock")
	t0 = time.Now()
	lock, err := lockFile(ctx, env, filepath.Join(dd, "build.lock"), true)
	if err != nil {
		return res(plugin.Cancelled, err.Error())
	}
	buildSkipped := false
	var xctestrun string
	if run := current(key(SourceFingerprint(cfg.Workdir, cfg.FingerprintPaths))); run != "" {
		buildSkipped = true
		xctestrun = cloneProducts(run)
	}
	lock.unlock()
	if !buildSkipped {
		lock, err = lockFile(ctx, env, filepath.Join(dd, "build.lock"), false)
		if err != nil {
			return res(plugin.Cancelled, err.Error())
		}
		defer lock.unlock()
		timings["lock_wait"] = time.Since(t0).Seconds()
		k := key(SourceFingerprint(cfg.Workdir, cfg.FingerprintPaths))
		if current(k) != "" {
			buildSkipped = true // another job built it while we waited
		} else {
			os.Remove(stampPath)
			var slot *fileLock
			if c.MaxConcurrentBuilds <= 1 {
				env.Phase("waiting for a build slot")
				if slot, err = lockFile(ctx, env, filepath.Join(c.Home, "build-slot.lock"), false); err != nil {
					return res(plugin.Cancelled, err.Error())
				}
			}
			if cfg.Generate != "" {
				r := run("generating project", []string{"/bin/sh", "-c", cfg.Generate}, 10*time.Minute, false)
				if out, stop := stopped(r, "the generate command"); stop {
					slot.unlock()
					return out
				}
				if !r.OK() {
					slot.unlock()
					out := res(plugin.BuildFail, fmt.Sprintf("generate command failed: %s (exit %d)", cfg.Generate, r.ExitCode))
					return out
				}
			}
			entries, _ := os.ReadDir(products)
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".xctestrun") {
					os.Remove(filepath.Join(products, e.Name()))
				}
			}
			args := append([]string{c.Xcodebuild, "build-for-testing"}, containerArgs(cfg)...)
			args = append(args, "-destination", "platform="+pool.Destination+",id="+dev.UDID, "-derivedDataPath", dd)
			args = append(args, cfg.BuildArgs...)
			t1 := time.Now()
			var targets TargetCounter
			r := runCounted("building", args, time.Duration(a.BuildTimeout)*time.Second, true, func(l string) {
				if targets.Line(l) {
					env.Progress("targets", targets.Done(), targets.Total())
				}
			})
			timings["build"] = time.Since(t1).Seconds()
			slot.unlock()
			if out, stop := stopped(r, "the build"); stop {
				out.Errors = []string{lastLines(r.Output, 15)}
				return out
			}
			built := newestXCTestRun(products, cfg.TestPlan)
			if !r.OK() || built == "" {
				out := res(plugin.BuildFail, fmt.Sprintf("build failed (exit %d)", r.ExitCode))
				if out.Errors = BuildErrors(r.Output, 20); len(out.Errors) == 0 {
					out.Errors = []string{lastLines(r.Output, 15)}
				}
				return out
			}
			_ = store.WriteJSON(stampPath, stamp{Key: k, XCTestRun: built, BuiltAt: time.Now().UTC()})
		}
		xctestrun = cloneProducts(current(k))
		lock.unlock()
	}
	if xctestrun == "" {
		return res(plugin.Infra, "could not copy the built products for testing")
	}
	if buildSkipped {
		notes = append(notes, "build skipped")
	}
	info, err := ReadXCTestRun(xctestrun)
	if err != nil {
		return res(plugin.Infra, "could not read "+filepath.Base(xctestrun)+": "+err.Error())
	}
	bundle := filepath.Join(job.Dir, "Test.xcresult")
	testArgs := []string{c.Xcodebuild, "test-without-building", "-xctestrun", xctestrun,
		"-destination", "platform=" + pool.Destination + ",id=" + dev.UDID, "-resultBundlePath", bundle,
		// One simulator per job; parallelism comes from the pool, not from xcodebuild's clones.
		"-parallel-testing-enabled", "NO"}
	if a.TestTimeout > 0 {
		t := fmt.Sprint(a.TestTimeout)
		testArgs = append(testArgs, "-test-timeouts-enabled", "YES", "-default-test-execution-time-allowance", t,
			"-maximum-test-execution-time-allowance", t)
	}
	testArgs = append(testArgs, info.FilterArgs(a.Kind, a.Only, a.Skip)...)

	for attempt := 1; attempt <= 2; attempt++ {
		if attempt > 1 {
			env.Phase("healing simulator")
			_, healed, err := pool.BootHealthy(env, idx, 1)
			notes = append(notes, healed...)
			if err != nil {
				return res(plugin.Infra, "simulator would not boot after a failed run: "+err.Error())
			}
		}
		os.RemoveAll(bundle)
		t1 := time.Now()
		// xcodebuild prints no test total up front, so the count runs without one (shown as "tests 37").
		var tests TestCounter
		r := runCounted("testing", testArgs, time.Duration(a.TimeoutSec)*time.Second, false, func(l string) {
			if tests.Line(l) {
				env.Progress("tests", tests.Done(), 0)
			}
		})
		timings["test"] += time.Since(t1).Seconds()
		if out, stop := stopped(r, "the test run"); stop {
			if s, ok := p.summary(ctx, env, c, bundle); ok {
				out.Counts = map[string]int{"passed": s.Passed, "failed": s.Failed}
				out.Failures = failures(s.Failures)
			}
			return out
		}
		s, ok := p.summary(ctx, env, c, bundle)
		if ok && (s.Total > 0 || r.ExitCode == 0) {
			artifacts["xcresult"] = bundle
			p.recordDurations(ctx, env, c, bundle, filepath.Join(dd, "durations.json"))
			fs := s.Failures
			if len(fs) > 0 {
				if files := p.exportAttachments(ctx, env, c, bundle, filepath.Join(job.Dir, "attachments")); files != nil {
					fs = AttachFiles(files, fs)
					artifacts["attachments"] = filepath.Join(job.Dir, "attachments")
				}
			}
			var out plugin.Result
			switch {
			case s.Total == 0:
				out = res(plugin.Infra, "no tests ran (check only / kind)")
			case s.Failed > 0 || s.Result == "Failed":
				out = res(plugin.Failed, fmt.Sprintf("%d failed, %d passed%s", s.Failed, s.Passed, skipped(s.Skipped)))
			default:
				out = res(plugin.Passed, fmt.Sprintf("%d passed%s", s.Passed, skipped(s.Skipped)))
			}
			out.Counts = map[string]int{"passed": s.Passed, "failed": s.Failed, "skipped": s.Skipped}
			out.Failures = failures(fs)
			return out
		}
		env.Logf("test run without a usable result bundle (exit %d), attempt %d", r.ExitCode, attempt)
		notes = append(notes, fmt.Sprintf("test run %d produced no results (exit %d)", attempt, r.ExitCode))
	}
	return res(plugin.Infra, "tests did not produce results")
}

func skipped(n int) string {
	if n > 0 {
		return fmt.Sprintf(", %d skipped", n)
	}
	return ""
}

func failures(fs []TestFailure) []plugin.Failure {
	out := make([]plugin.Failure, 0, len(fs))
	for _, f := range fs {
		out = append(out, plugin.Failure{ID: f.Test, Message: f.Message, Attachments: f.Attachments})
	}
	return out
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (Plugin) xcresult(ctx context.Context, env plugin.Env, c Config, args ...string) (string, bool) {
	r := env.Exec(ctx, append([]string{c.Xcrun, "xcresulttool"}, args...), plugin.ExecOptions{Timeout: 5 * time.Minute, Capture: true, Quiet: true})
	return r.Output, r.OK()
}

func (p Plugin) summary(ctx context.Context, env plugin.Env, c Config, bundle string) (Summary, bool) {
	if _, err := os.Stat(bundle); err != nil {
		return Summary{}, false
	}
	out, ok := p.xcresult(ctx, env, c, "get", "test-results", "summary", "--path", bundle, "--compact")
	if !ok {
		return Summary{}, false
	}
	s, err := ParseSummary([]byte(out))
	return s, err == nil
}

func (p Plugin) recordDurations(ctx context.Context, env plugin.Env, c Config, bundle, file string) {
	out, ok := p.xcresult(ctx, env, c, "get", "test-results", "tests", "--path", bundle, "--compact")
	if !ok {
		return
	}
	fresh, err := ClassDurations([]byte(out))
	if err != nil || len(fresh) == 0 {
		return
	}
	all := map[string]float64{}
	_ = store.ReadJSON(file, &all)
	for k, v := range fresh {
		all[k] = v
	}
	_ = store.WriteJSON(file, all)
}

func (p Plugin) exportAttachments(ctx context.Context, env plugin.Env, c Config, bundle, dir string) map[string][]string {
	os.RemoveAll(dir)
	os.MkdirAll(dir, 0o755)
	if _, ok := p.xcresult(ctx, env, c, "export", "attachments", "--path", bundle, "--output-path", dir, "--only-failures"); !ok {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil
	}
	files, err := ParseAttachmentManifest(data, dir)
	if err != nil || len(files) == 0 {
		return nil
	}
	return files
}
