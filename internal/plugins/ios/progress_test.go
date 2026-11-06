package ios

import "testing"

func TestTestCounter(t *testing.T) {
	var c TestCounter
	changed := 0
	for _, l := range []string{
		"Test Suite 'All tests' started at 2026-11-06 12:00:00.000.",
		"Test Case '-[AppTests.LoginTests testEmpty]' started.",
		"Test Case '-[AppTests.LoginTests testEmpty]' passed (0.003 seconds).",
		"/src/LoginTests.swift:12: error: -[AppTests.LoginTests testBad] : XCTAssertEqual failed",
		"Test Case '-[AppTests.LoginTests testBad]' failed (0.120 seconds).",
		"Test case 'LoginTests.testBad()' failed on 'Clone 1 of iPhone 16 - App (123)' (0.120 seconds)", // new format
		"Test case 'Parser/handles don't-care input()' passed on 'iPhone 16' (0.001 seconds)",           // a quote in the name
		"Test Case '-[AppTests.LoginTests testBad]' passed (0.100 seconds).",                            // retried: counted once
		"    Test Case '-[AppTests.Slow testSkip]' skipped (0.000 seconds).",
		"Test Suite 'LoginTests' passed at 2026-11-06 12:00:01.000.",
		"Executed 5 tests, with 1 failure (0 unexpected) in 0.3 (0.3) seconds",
		"Test Case 'not finished' passedx",
	} {
		if c.Line(l) {
			changed++
		}
	}
	if c.Done() != 5 || changed != 5 {
		t.Fatalf("done %d, changed %d times; want 5 and 5", c.Done(), changed)
	}
}

func TestTargetCounter(t *testing.T) {
	var c TargetCounter
	for _, l := range []string{
		"ComputeTargetDependencyGraph",
		"note: Building targets in dependency order",
		"note: Target dependency graph (3 targets)",
		"    Target 'AppTests' in project 'App'",
		"        ➜ Explicit dependency on target 'App' in project 'App'",
		"SwiftDriver App normal arm64 com.apple.xcode.tools.swift.compiler (in target 'App' from project 'App')",
		"CompileSwift normal arm64 /src/A.swift (in target 'App' from project 'App')",
		"CompileSwift normal arm64 /src/Kit.swift (in target 'Kit' from project 'Kit')",
	} {
		c.Line(l)
	}
	if c.Done() != 2 || c.Total() != 3 {
		t.Fatalf("targets %d/%d, want 2/3", c.Done(), c.Total())
	}
	if !c.Line("Ld /dd/AppTests (in target 'AppTests' from project 'App')") || c.Done() != 3 {
		t.Fatalf("third target not counted: %d", c.Done())
	}
	if c.Line("Ld /dd/AppTests (in target 'AppTests' from project 'App')") {
		t.Fatal("a target counted twice")
	}
}
