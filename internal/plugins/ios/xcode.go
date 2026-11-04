// Package ios is the iOS simulator plugin: simq's harness ported to Go. This file holds the parsers for what
// Xcode's tools write: .xctestrun plists, xcresulttool JSON, test enumerations, build logs.
package ios

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// TestKind selects test bundles.
type TestKind string

const (
	AllTests  TestKind = "all"
	UnitTests TestKind = "unit"
	UITests   TestKind = "ui"
)

// Target is a test bundle listed in an .xctestrun file.
type Target struct {
	Name string
	IsUI bool
}

// XCTestRun is what an .xctestrun file says about its test bundles (format 1 and 2).
type XCTestRun struct{ Targets []Target }

// ReadXCTestRun parses an .xctestrun file.
func ReadXCTestRun(path string) (XCTestRun, error) {
	f, err := os.Open(path)
	if err != nil {
		return XCTestRun{}, err
	}
	defer f.Close()
	v, err := decodePlist(f)
	if err != nil {
		return XCTestRun{}, err
	}
	root, ok := v.(map[string]any)
	if !ok {
		return XCTestRun{}, fmt.Errorf("%s: not a dictionary", path)
	}
	var out XCTestRun
	seen := map[string]bool{}
	if configs, ok := root["TestConfigurations"].([]any); ok { // format 2
		for _, c := range configs {
			cm, _ := c.(map[string]any)
			targets, _ := cm["TestTargets"].([]any)
			for _, t := range targets {
				tm, _ := t.(map[string]any)
				name, _ := tm["BlueprintName"].(string)
				if name == "" || seen[name] {
					continue
				}
				seen[name] = true
				ui, _ := tm["IsUITestBundle"].(bool)
				out.Targets = append(out.Targets, Target{Name: name, IsUI: ui})
			}
		}
		return out, nil
	}
	for k, v := range root { // format 1: one key per target
		if strings.HasPrefix(k, "__") {
			continue
		}
		tm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		ui, _ := tm["IsUITestBundle"].(bool)
		out.Targets = append(out.Targets, Target{Name: k, IsUI: ui})
	}
	sort.Slice(out.Targets, func(a, b int) bool { return out.Targets[a].Name < out.Targets[b].Name })
	return out, nil
}

// FilterArgs are the -only-testing / -skip-testing arguments for a job's selection.
func (x XCTestRun) FilterArgs(kind TestKind, only, skip []string) []string {
	var args []string
	if len(only) > 0 {
		for _, o := range only {
			args = append(args, "-only-testing:"+o)
		}
	} else if kind == UnitTests || kind == UITests {
		for _, t := range x.Targets {
			if t.IsUI == (kind == UITests) {
				args = append(args, "-only-testing:"+t.Name)
			}
		}
	}
	for _, s := range skip {
		args = append(args, "-skip-testing:"+s)
	}
	return args
}

// TestFailure is one failed test.
type TestFailure struct {
	Test        string   `json:"test"`
	Target      string   `json:"target,omitempty"`
	Message     string   `json:"message"`
	Attachments []string `json:"attachments,omitempty"`
}

// Summary is what `xcresulttool get test-results summary` says, reduced to what a client needs.
type Summary struct {
	Result   string
	Passed   int
	Failed   int
	Skipped  int
	Total    int
	Failures []TestFailure
}

// ParseSummary parses `xcrun xcresulttool get test-results summary --compact` output (warnings before the JSON
// are skipped).
func ParseSummary(data []byte) (Summary, error) {
	if i := strings.IndexByte(string(data), '{'); i > 0 {
		data = data[i:]
	}
	var raw struct {
		Result       string `json:"result"`
		Passed       int    `json:"passedTests"`
		Failed       int    `json:"failedTests"`
		Skipped      int    `json:"skippedTests"`
		Total        int    `json:"totalTestCount"`
		TestFailures []struct {
			TestName   string `json:"testName"`
			Target     string `json:"targetName"`
			Identifier string `json:"testIdentifierString"`
			Text       string `json:"failureText"`
		} `json:"testFailures"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return Summary{}, err
	}
	s := Summary{Result: raw.Result, Passed: raw.Passed, Failed: raw.Failed, Skipped: raw.Skipped, Total: raw.Total}
	if s.Result == "" {
		s.Result = "unknown"
	}
	for _, f := range raw.TestFailures {
		name := f.Identifier
		if name == "" {
			name = f.TestName
		}
		if name == "" {
			name = "?"
		}
		test := name
		if f.Target != "" && !strings.HasPrefix(name, f.Target+"/") {
			test = f.Target + "/" + name
		}
		s.Failures = append(s.Failures, TestFailure{Test: test, Target: f.Target, Message: f.Text})
	}
	return s, nil
}

// BuildErrors picks the lines of an xcodebuild log worth showing when a build fails.
func BuildErrors(log string, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(log, "\n") {
		l := strings.TrimSpace(line)
		if !(strings.Contains(l, " error: ") || strings.HasPrefix(l, "error: ") || strings.HasPrefix(l, "xcodebuild: error:")) {
			continue
		}
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ParseEnumeration reads `xcodebuild -enumerate-tests -test-enumeration-style flat -test-enumeration-format json`.
func ParseEnumeration(data []byte) ([]string, error) {
	var raw struct {
		Values []struct {
			Enabled []struct {
				Identifier string `json:"identifier"`
			} `json:"enabledTests"`
		} `json:"values"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, v := range raw.Values {
		for _, t := range v.Enabled {
			if t.Identifier != "" && !seen[t.Identifier] {
				seen[t.Identifier] = true
				out = append(out, t.Identifier)
			}
		}
	}
	return out, nil
}

// ClassOf maps `Target/Class/test()` to `Target/Class` (nested Swift Testing suites stay with their top suite).
func ClassOf(test string) string {
	parts := strings.Split(test, "/")
	if len(parts) >= 2 {
		return parts[0] + "/" + parts[1]
	}
	return test
}

// PlanShards deals test classes into at most n groups, longest-processing-time first: each class, heaviest
// first, onto the group with the least work. A class without history weighs its test count times a per-test
// estimate: the lower median of known classes in the same target (UI and unit targets differ by orders of
// magnitude), else of all known classes, else 1s.
func PlanShards(tests []string, n int, durations map[string]float64) [][]string {
	counts := map[string]int{}
	var order []string
	for _, t := range tests {
		c := ClassOf(t)
		if counts[c] == 0 {
			order = append(order, c)
		}
		counts[c]++
	}
	lowerMedian := func(xs []float64) (float64, bool) {
		if len(xs) == 0 {
			return 0, false
		}
		s := append([]float64(nil), xs...)
		sort.Float64s(s)
		return s[(len(s)-1)/2], true
	}
	target := func(c string) string { return strings.SplitN(c, "/", 2)[0] }
	type known struct {
		class   string
		perTest float64
	}
	var ks []known
	for c, d := range durations {
		if counts[c] > 0 {
			ks = append(ks, known{c, d / float64(counts[c])})
		}
	}
	all := make([]float64, 0, len(ks))
	for _, k := range ks {
		all = append(all, k.perTest)
	}
	global, ok := lowerMedian(all)
	if !ok {
		global = 1
	}
	estimate := func(c string) float64 {
		if d, ok := durations[c]; ok {
			return d
		}
		var same []float64
		for _, k := range ks {
			if target(k.class) == target(c) {
				same = append(same, k.perTest)
			}
		}
		per, ok := lowerMedian(same)
		if !ok {
			per = global
		}
		return float64(counts[c]) * per
	}
	type wc struct {
		class  string
		weight float64
	}
	weighted := make([]wc, 0, len(order))
	for _, c := range order {
		weighted = append(weighted, wc{c, estimate(c)})
	}
	sort.SliceStable(weighted, func(a, b int) bool {
		if weighted[a].weight != weighted[b].weight {
			return weighted[a].weight > weighted[b].weight
		}
		return weighted[a].class < weighted[b].class
	})
	if n > len(weighted) {
		n = len(weighted)
	}
	if n < 1 {
		n = 1
	}
	groups := make([][]string, n)
	load := make([]float64, n)
	for _, w := range weighted {
		i := 0
		for j := 1; j < n; j++ {
			if load[j] < load[i] {
				i = j
			}
		}
		groups[i] = append(groups[i], w.class)
		load[i] += w.weight
	}
	var out [][]string
	for _, g := range groups {
		if len(g) > 0 {
			sort.Strings(g)
			out = append(out, g)
		}
	}
	return out
}

// ClassDurations reads seconds per `Target/Class` from `xcresulttool get test-results tests`, keyed by each test
// case's identifier (`Class/test()`), not by suite names, which for Swift Testing are display names.
func ClassDurations(data []byte) (map[string]float64, error) {
	if i := strings.IndexByte(string(data), '{'); i > 0 {
		data = data[i:]
	}
	type node struct {
		NodeType   string  `json:"nodeType"`
		Name       string  `json:"name"`
		Identifier string  `json:"nodeIdentifier"`
		Duration   float64 `json:"durationInSeconds"`
		Children   []node  `json:"children"`
	}
	var raw struct {
		TestNodes []node `json:"testNodes"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	out := map[string]float64{}
	var walk func(n node, target string)
	walk = func(n node, target string) {
		if strings.HasSuffix(n.NodeType, "test bundle") {
			target = n.Name
		}
		if n.NodeType == "Test Case" {
			id := n.Identifier
			if id == "" {
				id = n.Name
			}
			cls, _, found := strings.Cut(id, "/")
			if target != "" && found {
				out[target+"/"+cls] += n.Duration
			}
			return
		}
		for _, c := range n.Children {
			walk(c, target)
		}
	}
	for _, n := range raw.TestNodes {
		walk(n, "")
	}
	return out, nil
}

// ParseAttachmentManifest reads `xcresulttool export attachments`'s manifest.json: test identifier → files.
func ParseAttachmentManifest(data []byte, dir string) (map[string][]string, error) {
	var raw []struct {
		TestIdentifier string `json:"testIdentifier"`
		Attachments    []struct {
			Exported string `json:"exportedFileName"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, e := range raw {
		if e.TestIdentifier == "" {
			continue
		}
		for _, a := range e.Attachments {
			if a.Exported != "" {
				out[e.TestIdentifier] = append(out[e.TestIdentifier], filepath.Join(dir, a.Exported))
			}
		}
	}
	return out, nil
}

// AttachFiles adds each failure's exported files; manifest ids omit the target (`Class/test()`), failures
// carry it.
func AttachFiles(files map[string][]string, failures []TestFailure) []TestFailure {
	out := make([]TestFailure, len(failures))
	for i, f := range failures {
		set := map[string]bool{}
		for id, fs := range files {
			if f.Test == id || strings.HasSuffix(f.Test, "/"+id) {
				for _, p := range fs {
					set[p] = true
				}
			}
		}
		if len(set) > 0 {
			f.Attachments = nil
			for p := range set {
				f.Attachments = append(f.Attachments, p)
			}
			sort.Strings(f.Attachments)
		}
		out[i] = f
	}
	return out
}
