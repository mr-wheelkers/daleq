package ios

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const xctestrunV2 = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>TestConfigurations</key><array><dict><key>Name</key><string>Default</string><key>TestTargets</key><array>
    <dict><key>BlueprintName</key><string>FakeTests</string><key>IsUITestBundle</key><false/><key>TestTimeoutsEnabled</key><true/></dict>
    <dict><key>BlueprintName</key><string>FakeUITests</string><key>IsUITestBundle</key><true/><key>Retries</key><integer>2</integer></dict>
  </array></dict></array>
  <key>__xctestrun_metadata__</key><dict><key>FormatVersion</key><integer>2</integer></dict>
</dict></plist>`

const xctestrunV1 = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>ZTests</key><dict><key>TestBundlePath</key><string>x</string><key>Ratio</key><real>1.5</real></dict>
  <key>AppUITests</key><dict><key>IsUITestBundle</key><true/></dict>
  <key>__xctestrun_metadata__</key><dict><key>FormatVersion</key><integer>1</integer></dict>
</dict></plist>`

func write(t *testing.T, content string) string {
	p := filepath.Join(t.TempDir(), "x.xctestrun")
	os.WriteFile(p, []byte(content), 0o644)
	return p
}

func TestXCTestRunAndFilters(t *testing.T) {
	x, err := ReadXCTestRun(write(t, xctestrunV2))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(x.Targets, []Target{{"FakeTests", false}, {"FakeUITests", true}}) {
		t.Fatalf("%+v", x.Targets)
	}
	eq := func(got, want []string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%v != %v", got, want)
		}
	}
	eq(x.FilterArgs(UnitTests, nil, nil), []string{"-only-testing:FakeTests"})
	eq(x.FilterArgs(UITests, nil, []string{"FakeUITests/Slow"}), []string{"-only-testing:FakeUITests", "-skip-testing:FakeUITests/Slow"})
	eq(x.FilterArgs(UnitTests, []string{"FakeTests/A"}, nil), []string{"-only-testing:FakeTests/A"})
	eq(x.FilterArgs(AllTests, nil, nil), nil)

	x1, err := ReadXCTestRun(write(t, xctestrunV1))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(x1.Targets, []Target{{"AppUITests", true}, {"ZTests", false}}) {
		t.Fatalf("%+v", x1.Targets)
	}
}

func TestSummary(t *testing.T) {
	s, err := ParseSummary([]byte(`warning: something
{"result":"Failed","passedTests":3,"failedTests":1,"skippedTests":1,"totalTestCount":5,
 "testFailures":[{"testName":"testBad()","targetName":"T","testIdentifierString":"Suite/testBad()","failureText":"boom"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Failed != 1 || s.Total != 5 || s.Result != "Failed" {
		t.Fatalf("%+v", s)
	}
	if !reflect.DeepEqual(s.Failures, []TestFailure{{Test: "T/Suite/testBad()", Target: "T", Message: "boom"}}) {
		t.Fatalf("%+v", s.Failures)
	}
}

func TestShardPlanner(t *testing.T) {
	tests := []string{"T/A/a()", "T/A/b()", "T/B/a()", "T/C/a()", "T/D/a()", "UI/Login/a()", "UI/Login/b()"}
	groups := PlanShards(tests, 2, map[string]float64{"UI/Login": 100, "T/A": 20})
	if len(groups) != 2 {
		t.Fatal(groups)
	}
	found := false
	all := map[string]bool{}
	for _, g := range groups {
		if reflect.DeepEqual(g, []string{"UI/Login"}) {
			found = true
		}
		for _, c := range g {
			all[c] = true
		}
	}
	if !found || len(all) != 5 {
		t.Fatalf("the slow class gets a shard of its own: %v", groups)
	}
	if n := len(PlanShards(tests, 10, nil)); n != 5 {
		t.Fatalf("never more shards than classes: %d", n)
	}
	if g := PlanShards([]string{"T/A/a()"}, 3, nil); !reflect.DeepEqual(g, [][]string{{"T/A"}}) {
		t.Fatal(g)
	}
	if ClassOf("Pkg/Suite/Nested/test()") != "Pkg/Suite" {
		t.Fatal("classOf")
	}
}

func TestEnumerationAndDurations(t *testing.T) {
	e, err := ParseEnumeration([]byte(`{"errors":[],"values":[{"enabledTests":[{"identifier":"T/A/a()"},{"identifier":"T/B/b()"}],"disabledTests":[]}]}`))
	if err != nil || !reflect.DeepEqual(e, []string{"T/A/a()", "T/B/b()"}) {
		t.Fatal(e, err)
	}
	d, err := ClassDurations([]byte(`{"testNodes":[{"nodeType":"Test Plan","children":[{"nodeType":"UI test bundle","name":"AppUITests","children":[{"nodeType":"Test Suite","name":"LoginTests","children":[{"nodeType":"Test Case","nodeIdentifier":"LoginTests/testA()","durationInSeconds":3.5},{"nodeType":"Test Case","nodeIdentifier":"LoginTests/testB()","durationInSeconds":1.5}]}]},{"nodeType":"Unit test bundle","name":"FeatureTests","children":[{"nodeType":"Test Suite","name":"Brief cards: evening preview","children":[{"nodeType":"Test Suite","name":"EveningPreviewTests","children":[{"nodeType":"Test Case","nodeIdentifier":"EveningPreviewTests/moves()","durationInSeconds":2}]}]}]}]}]}`))
	if err != nil || !reflect.DeepEqual(d, map[string]float64{"AppUITests/LoginTests": 5, "FeatureTests/EveningPreviewTests": 2}) {
		t.Fatal(d, err)
	}
}

func TestAttachments(t *testing.T) {
	files, err := ParseAttachmentManifest([]byte(`[{"testIdentifier":"LoginTests/testLogin()","attachments":[{"exportedFileName":"a.png"},{"exportedFileName":"b.png"}]},{"testIdentifier":"Other/testX()","attachments":[]}]`), "/art")
	if err != nil {
		t.Fatal(err)
	}
	out := AttachFiles(files, []TestFailure{{Test: "AppUITests/LoginTests/testLogin()", Target: "AppUITests"}, {Test: "AppTests/Unrelated/testY()"}})
	want := []string{filepath.Join("/art", "a.png"), filepath.Join("/art", "b.png")}
	if !reflect.DeepEqual(out[0].Attachments, want) || out[1].Attachments != nil {
		t.Fatalf("%+v", out)
	}
}

func TestBuildErrors(t *testing.T) {
	log := "CompileSwift\n/a/B.swift:3:1: error: cannot find 'x' in scope\nwarning: meh\n/a/B.swift:3:1: error: cannot find 'x' in scope\nxcodebuild: error: Scheme Foo is not currently configured\n"
	got := BuildErrors(log, 20)
	if !reflect.DeepEqual(got, []string{"/a/B.swift:3:1: error: cannot find 'x' in scope", "xcodebuild: error: Scheme Foo is not currently configured"}) {
		t.Fatal(got)
	}
}
