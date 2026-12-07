// The iOS plugin is not built on Windows (ios.go), so neither are its tests.
//go:build !windows

package ios_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	_ "github.com/mr-wheelkers/daleq/internal/plugins/ios"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

// harness: a daemon with the iOS plugin on the fake xcodebuild/xcrun shims and no simulators.
type harness struct {
	t       *testing.T
	d       *server.Daemon
	state   string // the shims' state ($FAKE_STATE)
	project string
}

func newHarness(t *testing.T, workers int) *harness {
	t.Helper()
	shims, _ := filepath.Abs("testdata")
	h := &harness{t: t, state: t.TempDir(), project: t.TempDir()}
	t.Setenv("FAKE_STATE", h.state)
	os.WriteFile(filepath.Join(h.project, "A.swift"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(h.project, ".simq.toml"), []byte("project = \"Fake.xcodeproj\"\nscheme = \"Fake\"\ntest_timeout = 60\n"), 0o644)
	root := t.TempDir()
	cfg, _ := json.Marshal(map[string]any{"fake_simulators": true, "workers": workers, "home": filepath.Join(root, "ios"),
		"xcodebuild": filepath.Join(shims, "xcodebuild"), "xcrun": filepath.Join(shims, "xcrun")})
	d, err := server.New(store.Paths{Root: root}, server.Config{PollMillis: 30, CPUBudget: 8, Plugins: map[string]json.RawMessage{"ios": cfg}},
		func(p store.Paths, id string) (int, error) {
			go supervisor.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 300 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
			return os.Getpid(), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	d.Start()
	t.Cleanup(func() {
		for _, v := range d.List(0, true) {
			if v.State.Active() {
				d.Cancel(v.ID)
			}
		}
		time.Sleep(300 * time.Millisecond)
		d.Stop()
	})
	h.d = d
	return h
}

func (h *harness) set(name, value string) {
	os.WriteFile(filepath.Join(h.state, name), []byte(value), 0o644)
}

func (h *harness) lines(name string) []string {
	data, _ := os.ReadFile(filepath.Join(h.state, name))
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (h *harness) run(args string) (model.View, plugin.Result) {
	h.t.Helper()
	v, err := h.d.Submit(model.Request{Plugin: "ios", Args: json.RawMessage(args), Cwd: h.project, Key: "-"})
	if err != nil {
		h.t.Fatal(err)
	}
	v, err = h.d.Wait(v.ID, 60*time.Second, false)
	if err != nil || !v.State.Terminal() {
		h.t.Fatalf("%v %s", err, v.State)
	}
	var r plugin.Result
	if err := json.Unmarshal(v.Result, &r); err != nil {
		log, _ := os.ReadFile(h.d.Paths.Log(v.ID))
		h.t.Fatalf("no result (%s %s): %s", v.State, v.KillReason, log)
	}
	return v, r
}

func TestPassThenSkipBuildThenRebuildAfterChange(t *testing.T) {
	h := newHarness(t, 1)
	v, r := h.run(`{}`)
	if r.Status != plugin.Passed || r.Counts["passed"] != 4 || v.State != model.Succeeded || *v.ExitCode != 0 {
		t.Fatalf("%s %+v", v.State, r)
	}
	if len(h.lines("builds")) != 1 || !strings.Contains(h.lines("tests")[0], "-parallel-testing-enabled NO") ||
		!strings.Contains(h.lines("tests")[0], "-default-test-execution-time-allowance 60") {
		t.Fatalf("builds %v tests %v", h.lines("builds"), h.lines("tests"))
	}
	if v.Slots[0].String() != "sim/1" {
		t.Fatal(v.Slots)
	}

	_, r = h.run(`{"kind":"unit"}`)
	if !strings.Contains(r.Summary, "build skipped") || len(h.lines("builds")) != 1 {
		t.Fatalf("unchanged source skips the build: %s %v", r.Summary, h.lines("builds"))
	}
	if tl := h.lines("tests")[1]; !strings.Contains(tl, "-only-testing:FakeTests") || strings.Contains(tl, "FakeUITests") {
		t.Fatal(tl)
	}

	time.Sleep(10 * time.Millisecond)
	os.WriteFile(filepath.Join(h.project, "A.swift"), []byte("changed"), 0o644)
	_, r = h.run(`{}`)
	if strings.Contains(r.Summary, "build skipped") || len(h.lines("builds")) != 2 {
		t.Fatalf("a changed tree rebuilds: %s", r.Summary)
	}
}

func TestFailingTestsAndBuildFailure(t *testing.T) {
	h := newHarness(t, 1)
	h.set("test-mode", "fail")
	v, r := h.run(`{}`)
	if r.Status != plugin.Failed || *v.ExitCode != 1 || len(r.Failures) != 1 || r.Failures[0].ID != "FakeTests/testBad()" {
		t.Fatalf("%+v", r)
	}
	if len(r.Failures[0].Attachments) != 1 || !strings.HasSuffix(r.Failures[0].Attachments[0], "testBad_1.png") {
		t.Fatalf("failure attachments: %+v", r.Failures[0])
	}
	h.set("build-fail", "")
	os.WriteFile(filepath.Join(h.project, "A.swift"), []byte("b"), 0o644)
	v, r = h.run(`{}`)
	if r.Status != plugin.BuildFail || *v.ExitCode != 2 || len(r.Errors) != 1 || r.Errors[0] != "/src/App.swift:3:1: error: fake build error" {
		t.Fatalf("%+v", r)
	}
}

func TestHangingRunIsIdleKilledAndTheSimulatorHealed(t *testing.T) {
	h := newHarness(t, 1)
	h.set("test-mode", "hang")
	start := time.Now()
	v, r := h.run(`{"idle_timeout":2,"timeout":600}`)
	if r.Status != plugin.Timeout || !strings.Contains(r.Summary, "printed nothing") || time.Since(start) > 20*time.Second {
		t.Fatalf("%+v after %s", r, time.Since(start))
	}
	if v.State != model.TimedOut {
		t.Fatal(v.State)
	}
	// The slot was left dirty: a heal job runs before the next test job gets it.
	for i := 0; i < 100; i++ {
		if h.d.Pools()["sim"].Slots[0].State == plugin.SlotReady {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("slot not healed: %+v", h.d.Pools()["sim"].Slots[0])
}

func TestRunWithoutResultsIsRetriedOnceThenAnInfrastructureError(t *testing.T) {
	h := newHarness(t, 1)
	h.set("test-mode", "noresult")
	v, r := h.run(`{}`)
	if r.Status != plugin.Infra || *v.ExitCode != 4 || len(h.lines("tests")) != 2 || !strings.Contains(r.Summary, "fake heal") {
		t.Fatalf("%+v tests=%d", r, len(h.lines("tests")))
	}
}

func TestTwoSimulatorsShareOneBuild(t *testing.T) {
	h := newHarness(t, 2)
	h.set("build-seconds", "1")
	h.set("test-seconds", "1")
	var ids []string
	for i := 0; i < 2; i++ {
		v, err := h.d.Submit(model.Request{Plugin: "ios", Args: json.RawMessage(`{}`), Cwd: h.project, Key: "-"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	slots := map[string]bool{}
	for _, id := range ids {
		v, _ := h.d.Wait(id, 60*time.Second, false)
		if v.State != model.Succeeded {
			t.Fatalf("%s %s", v.State, v.KillReason)
		}
		slots[v.Slots[0].String()] = true
	}
	if len(slots) != 2 || len(h.lines("builds")) != 1 || len(h.lines("clashes")) != 0 {
		t.Fatalf("slots %v builds %d clashes %d", slots, len(h.lines("builds")), len(h.lines("clashes")))
	}
}

// Build and test progress are counted from xcodebuild's output while each step runs.
func TestProgressCountsFromXcodebuildOutput(t *testing.T) {
	h := newHarness(t, 1)
	h.set("build-seconds", "2")
	h.set("test-seconds", "2")
	v, err := h.d.Submit(model.Request{Plugin: "ios", Args: json.RawMessage(`{}`), Cwd: h.project, Key: "-"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		s, _ := h.d.Status(v.ID)
		if s.State.Terminal() {
			break
		}
		if s.Progress != nil {
			seen[s.Phase+": "+s.Progress.String()] = true
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The fake build reaches 2 of its 3 targets; the fake run finishes 4 tests (one skipped) and prints no total.
	for _, want := range []string{"building: targets 2/3", "testing: tests 4"} {
		if !seen[want] {
			t.Errorf("never saw %q; saw %v", want, seen)
		}
	}
	if v, _ = h.d.Wait(v.ID, 30*time.Second, false); v.State != model.Succeeded || v.Progress != nil {
		t.Fatalf("%s, progress after the end: %+v", v.State, v.Progress)
	}
}

func TestBadArguments(t *testing.T) {
	h := newHarness(t, 1)
	if _, err := h.d.Submit(model.Request{Plugin: "ios", Args: json.RawMessage(`{"kind":"perf"}`), Cwd: h.project}); err == nil {
		t.Fatal("bad kind accepted")
	}
	empty := t.TempDir()
	if _, err := h.d.Submit(model.Request{Plugin: "ios", Cwd: empty}); err == nil || !strings.Contains(err.Error(), "no scheme") {
		t.Fatal(err)
	}
}

// The default pools are sim (iPhone), ipad and watch, each up to max_devices deep and all in one group of that size.
func TestDefaultPoolsShareTheDeviceLimit(t *testing.T) {
	p, _ := plugin.Get("ios")
	specs, err := p.Pools(json.RawMessage(`{"fake_simulators":true,"workers":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range specs {
		got = append(got, fmt.Sprintf("%s:%d:%s:%s/%d", s.Name, s.Size, s.IDs[0], s.Group, s.GroupMax))
	}
	if want := "ipad:3:daleq-ipad-1:simulators/3 sim:2:daleq-1:simulators/3 watch:3:daleq-watch-1:simulators/3"; strings.Join(got, " ") != want {
		t.Fatalf("pools %v, want %s", got, want)
	}
	specs, _ = p.Pools(json.RawMessage(`{"fake_simulators":true,"max_devices":4,"pools":{"wrist":{"kind":"watch","size":1}}}`))
	if len(specs) != 1 || specs[0].Name != "wrist" || specs[0].Size != 1 || specs[0].GroupMax != 4 || specs[0].IDs[0] != "daleq-wrist-1" {
		t.Fatalf("%+v", specs)
	}
	if _, err := p.Pools(json.RawMessage(`{"fake_simulators":true,"pools":{"tv":{}}}`)); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("a pool of no known kind: %v", err)
	}
}

func TestWatchPoolRunsOnAWatchSimulator(t *testing.T) {
	h := newHarness(t, 1)
	v, r := h.run(`{"pool":"watch"}`)
	if v.State != model.Succeeded || r.Status != plugin.Passed || v.Slots[0].String() != "watch/1" {
		t.Fatalf("%s %+v %v", v.State, r, v.Slots)
	}
	if b := h.lines("builds"); len(b) != 1 || !strings.Contains(b[0], "platform=watchOS Simulator") {
		t.Fatalf("builds %q", b)
	}
	if _, err := h.d.Submit(model.Request{Plugin: "ios", Args: json.RawMessage(`{"pool":"tv"}`), Cwd: h.project}); err == nil || !strings.Contains(err.Error(), `no simulator pool "tv"`) {
		t.Fatal(err)
	}
}
