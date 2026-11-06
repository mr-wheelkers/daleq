package ios

import (
	"regexp"
	"strconv"
)

// Progress counters read xcodebuild's console output line by line, for plugin.Env.Progress. They count only what
// xcodebuild says happened; a total is reported only when xcodebuild printed one.

// testCaseLine is a finished test, in both XCTest's console format and the newer one that also covers Swift
// Testing under xcodebuild:
//
//	Test Case '-[AppTests.LoginTests testEmpty]' passed (0.003 seconds).
//	Test case 'LoginTests.testEmpty()' failed on 'Clone 1 of iPhone 16' (0.120 seconds)
var testCaseLine = regexp.MustCompile(`^\s*Test [Cc]ase '(.+)' (passed|failed|skipped)(\s|$|\.)`)

// TestCounter counts the distinct tests that have finished (passed, failed or skipped). A test retried after a
// failure counts once.
type TestCounter struct{ seen map[string]bool }

// Line reads one output line and reports whether the count changed.
func (c *TestCounter) Line(l string) bool {
	m := testCaseLine.FindStringSubmatch(l)
	if m == nil || c.seen[m[1]] {
		return false
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[m[1]] = true
	return true
}

// Done is the number of tests finished so far.
func (c *TestCounter) Done() int { return len(c.seen) }

var (
	// "note: Target dependency graph (3 targets)", printed once before the build starts.
	targetGraphLine = regexp.MustCompile(`Target dependency graph \((\d+) targets?\)`)
	// Every build step ends with the target it belongs to: "CompileSwift normal arm64 … (in target 'App' from project 'App')".
	inTargetLine = regexp.MustCompile(`\(in target '([^']+)' from project '([^']+)'\)`)
)

// TargetCounter counts the targets a build has reached (run a step for) out of the targets in its dependency
// graph. A target with nothing to rebuild may never show up, so a finished incremental build can end below
// the total: the count stays what xcodebuild said, it is not rounded up.
type TargetCounter struct {
	seen  map[string]bool
	total int
}

// Line reads one output line and reports whether the count or the total changed.
func (c *TargetCounter) Line(l string) bool {
	if m := targetGraphLine.FindStringSubmatch(l); m != nil {
		n, _ := strconv.Atoi(m[1])
		changed := n != c.total
		c.total = n
		return changed
	}
	m := inTargetLine.FindStringSubmatch(l)
	if m == nil {
		return false
	}
	key := m[2] + "/" + m[1]
	if c.seen[key] {
		return false
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[key] = true
	return true
}

// Done is the number of targets reached; Total the size of the dependency graph (0 = not printed yet).
func (c *TargetCounter) Done() int  { return len(c.seen) }
func (c *TargetCounter) Total() int { return c.total }
