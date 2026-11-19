package hook

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// skipRule finds the ways one language switches a test off (or, with `.only`, switches the others off).
type skipRule struct {
	lang string
	exts []string
	re   *regexp.Regexp
}

// skipRules is the table of skip markers. The guard counts them before and after a change: more is a new skip.
var skipRules = []skipRule{
	// t.Skip, b.Skipf, s.T().SkipNow; Ginkgo's X… and P… (pending) and F… (focus) forms.
	{"Go", []string{".go"}, regexp.MustCompile(
		`\b(t|b|tb|f|c|tt)\.Skip(Now|f)?\(|\(\)\.Skip(Now|f)?\(|\b[XPF](It|Describe|Context|Entry)\(`)},
	// XCTSkip, and Swift Testing's `.disabled(…)` trait: an argument, unlike SwiftUI's `.disabled(…)` modifier.
	{"Swift", []string{".swift"}, regexp.MustCompile(`\bXCTSkip(If|Unless)?\b|[(,]\s*\.disabled\(`)},
	// it.skip(, test.describe.skip(, test.fixme(, this.skip(), xit(, and the focus forms it.only( and fit(. A bare
	// `.skip(` is not enough: queries page with it.
	{"JavaScript and TypeScript", []string{".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts"}, regexp.MustCompile(
		`\b(it|test|describe|context|suite|specify|bench)(\.\w+)*\.(skip|fixme|only)\b|\bthis\.skip\(|` +
			`\b(xit|xtest|xdescribe|xcontext|xspecify|fit|fdescribe)\s*\(`)},
	{"Python", []string{".py"}, regexp.MustCompile(
		`\bpytest\.mark\.(skip|skipif|xfail)\b|\bpytest\.(skip|xfail)\(|\.skipTest\(|` +
			`@(unittest\.)?(skip|skipIf|skipUnless|expectedFailure)\b`)},
	{"Rust", []string{".rs"}, regexp.MustCompile(`#\[ignore\b`)},
	{"Java and Kotlin", []string{".java", ".kt"}, regexp.MustCompile(`@(Disabled|Ignore)\b`)},
}

// addedSkip names the skip marker that after has more of than before, in a file called name, or "".
func addedSkip(name, before, after string) string {
	ext := strings.ToLower(path.Ext(name))
	for _, r := range skipRules {
		for _, e := range r.exts {
			if e != ext {
				continue
			}
			was, now := r.re.FindAllString(before, -1), r.re.FindAllString(after, -1)
			if len(now) <= len(was) {
				continue
			}
			seen := map[string]int{}
			for _, m := range was {
				seen[m]--
			}
			for _, m := range now {
				if seen[m]++; seen[m] > 0 {
					return strings.TrimSpace(m)
				}
			}
			return strings.TrimSpace(now[len(now)-1])
		}
	}
	return ""
}

// thresholdRule finds coverage thresholds in the configuration files that hold them. re's first group is the name of
// the threshold and its second the number.
type thresholdRule struct {
	what   string
	files  []string // patterns, as in fileRule
	re     *regexp.Regexp
	looser int // +1 when a higher number asks for less (an allowed drop), -1 when a lower one does
}

const num = `(-?\d+(?:\.\d+)?|\.\d+)`

// Files that run the checks: a threshold there is a command-line flag or a variable.
var runnerFiles = []string{"Makefile", "makefile", "GNUmakefile", "*.mk", "justfile", "Justfile", "Taskfile.{yml,yaml}",
	"/.github/workflows/*", ".gitlab-ci.yml", "/.circleci/config.yml", "azure-pipelines.yml", "noxfile.py", "tox.ini",
	"pytest.ini", "pyproject.toml", "setup.cfg", "package.json", ".daleq.toml"}

// thresholdRules is the table of coverage thresholds.
var thresholdRules = []thresholdRule{
	{"Jest, Vitest, nyc or c8 coverage threshold", []string{"jest.config.*", "vitest.config.*", "vite.config.*",
		"package.json", ".nycrc", ".nycrc.*", "nyc.config.*", ".c8rc", ".c8rc.*"},
		regexp.MustCompile(`["']?\b(branches|functions|lines|statements)["']?\s*:\s*["']?` + num), -1},
	{"coverage.py fail_under", []string{".coveragerc", "pyproject.toml", "setup.cfg", "tox.ini"},
		regexp.MustCompile(`(?m)^\s*(fail_under)\s*=\s*["']?` + num), -1},
	{"Codecov target", []string{"codecov.{yml,yaml}", ".codecov.{yml,yaml}"},
		regexp.MustCompile(`(?m)^\s*(target)\s*:\s*["']?` + num), -1},
	{"Codecov allowed drop", []string{"codecov.{yml,yaml}", ".codecov.{yml,yaml}"},
		regexp.MustCompile(`(?m)^\s*(threshold)\s*:\s*["']?` + num), +1},
	{"go-test-coverage threshold", []string{".testcoverage.{yml,yaml}"},
		regexp.MustCompile(`(?m)^\s*(file|package|total)\s*:\s*` + num), -1},
	{"JaCoCo minimum", []string{"build.gradle", "build.gradle.kts", "pom.xml"},
		regexp.MustCompile(`\b(minimum)\b\s*[=>]\s*["']?` + num), -1},
	{"coverage flag", runnerFiles,
		regexp.MustCompile(`--(cov-fail-under|fail-under)(?:=|\s+)["']?` + num), -1},
	{"coverage threshold variable", runnerFiles, regexp.MustCompile(
		`(?i)\b(min(?:imum)?[_-]?cov(?:erage)?|cov(?:erage)?[_-]?(?:threshold|min(?:imum)?|target|fail[_-]?under))\b\s*[:=]\s*["']?` + num), -1},
}

var thresholdFiles = func() [][]*regexp.Regexp {
	out := make([][]*regexp.Regexp, len(thresholdRules))
	for i, r := range thresholdRules {
		for _, p := range r.files {
			out[i] = append(out[i], regexp.MustCompile("^"+globSource(p)))
		}
	}
	return out
}()

// thresholds reads the numbers of one rule out of a text, by threshold name, in the order they appear.
func (r thresholdRule) thresholds(text string) map[string][]float64 {
	out := map[string][]float64{}
	for _, m := range r.re.FindAllStringSubmatch(text, -1) {
		if f, err := strconv.ParseFloat(m[2], 64); err == nil {
			k := strings.ToLower(m[1])
			out[k] = append(out[k], f)
		}
	}
	return out
}

// loweredThreshold says how a change to the file rel (a slash path in the checkout) asks for less coverage than
// before: a threshold that went down, or one that is gone. "" when it does not.
func loweredThreshold(rel, before, after string) string {
	for i, r := range thresholdRules {
		named := false
		for _, re := range thresholdFiles[i] {
			named = named || re.MatchString(rel)
		}
		if !named {
			continue
		}
		was, now := r.thresholds(before), r.thresholds(after)
		for key, old := range was {
			cur := now[key]
			if len(cur) < len(old) {
				return fmt.Sprintf("removes a %s (%s)", r.what, key)
			}
			if len(cur) > len(old) { // some were added: compare the loosest of each
				old, cur = []float64{loosest(old, r.looser)}, []float64{loosest(cur, r.looser)}
			}
			for j := range old {
				if (cur[j]-old[j])*float64(r.looser) > 0 {
					return fmt.Sprintf("loosens a %s (%s: %s to %s)", r.what, key, number(old[j]), number(cur[j]))
				}
			}
		}
	}
	return ""
}

func loosest(l []float64, looser int) float64 {
	out := l[0]
	for _, f := range l[1:] {
		if (f-out)*float64(looser) > 0 {
			out = f
		}
	}
	return out
}

func number(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
