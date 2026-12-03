#!/bin/sh
# Fails when a branch changes tests that were already on its base branch, unless the change says tests were in
# scope. This is the CI half of daleq's test guard (README, "Test guard"): the hook stops an agent while it works,
# and this catches what got past the hook, whoever made the change. It needs git and a POSIX shell, nothing of
# daleq, so it can be copied into any repository.
#
#   sh scripts/check-test-integrity.sh [BASE]
#
#   BASE              what to compare with (default: $BASE_REF, else origin/$GITHUB_BASE_REF, else origin/main).
#                     The comparison starts where the branch left BASE, so fetch enough history (fetch-depth: 0).
#   TESTS_IN_SCOPE=1  the change may touch tests
#   PR_LABELS         the pull request's labels, separated by commas or line breaks; the label "tests-in-scope"
#                     (or $TESTS_LABEL) says the same
#   TEST_PATTERNS     more protected paths: extended regular expressions on the path from the repository root, one
#                     per line (the [guard] protect patterns of .daleq.toml are not read here)
#
# It reports test and snapshot files that were modified, deleted or renamed (new ones are fine), and files that
# were already there and gained a skip marker. It does not look at coverage thresholds.
# Exit 0: nothing found, or tests are in scope. 1: found something. 2: could not compare.
set -eu

base="${1:-${BASE_REF:-origin/${GITHUB_BASE_REF:-main}}}"
label="${TESTS_LABEL:-tests-in-scope}"

# The same files as fileRules in internal/hook/guard_files.go (a test there keeps the two lists in step).
patterns='(^|/)[^/]*_test\.go$
(^|/)[^/]*Tests?\.swift$
(^|/)Tests/
(^|/)[^/]*Tests/.*\.swift$
(^|/)[^/]*\.(test|spec|cy)\.(js|jsx|ts|tsx|mjs|cjs|mts|cts)$
(^|/)__tests__/
(^|/)(test_[^/]*|[^/]*_test|conftest)\.py$
(^|/)tests/(.*/)?[^/]*\.(py|rs)$
(^|/)src/test/
(^|/)[^/]*Tests?\.(java|kt|cs)$
(^|/)[^/]*_(spec|test)\.rb$
(^|/)[^/]*\.(golden|snap|ambr)$
(^|/)[^/]*\.approved\.[^/]*$
(^|/)(__snapshots__|__Snapshots__|__image_snapshots__)/'
if [ -n "${TEST_PATTERNS:-}" ]; then
	patterns="$patterns
$TEST_PATTERNS"
fi

# Skip markers, as in skipRules in internal/hook/guard_content.go. W stands in for \b, which awk does not have.
W='(^|[^A-Za-z0-9_])'
skips="$W"'(t|b|tb|f|c|tt)\.Skip(Now|f)?\(|\(\)\.Skip(Now|f)?\(|'"$W"'[XPF](It|Describe|Context|Entry)\(|'
skips="$skips$W"'XCTSkip|[(,][ \t]*\.disabled\(|'
skips="$skips$W"'(it|test|describe|context|suite|specify|bench)(\.[A-Za-z0-9_]+)*\.(skip|fixme|only)|'"$W"'this\.skip\(|'
skips="$skips$W"'(xit|xtest|xdescribe|xcontext|xspecify|fit|fdescribe)[ \t]*\(|'
skips="$skips"'pytest\.mark\.(skip|skipif|xfail)|pytest\.(skip|xfail)\(|\.skipTest\(|'
skips="$skips"'@(unittest\.)?(skip|skipIf|skipUnless|expectedFailure)|#\[ignore|@(Disabled|Ignore)'

if ! start=$(git merge-base "$base" HEAD 2>/dev/null); then
	echo "check-test-integrity: cannot compare HEAD with $base: fetch it with its history (fetch-depth: 0), or name the base branch" >&2
	exit 2
fi

# awk reads the expressions from the environment: -v would eat their backslashes.
files=$(git -c core.quotepath=false diff --name-status --no-renames --diff-filter=MD "$start" HEAD |
	RE="$(printf '%s\n' "$patterns" | grep -v '^[[:space:]]*$' | paste -sd '|' -)" \
		awk -F '\t' '$2 ~ ENVIRON["RE"] { print "  " $1 " " $2 }')

added=$(git -c core.quotepath=false diff -U0 --no-renames --diff-filter=M --src-prefix=a/ --dst-prefix=b/ "$start" HEAD -- \
	'*.go' '*.swift' '*.js' '*.jsx' '*.ts' '*.tsx' '*.mjs' '*.cjs' '*.mts' '*.cts' '*.py' '*.rs' '*.java' '*.kt' |
	RE="$skips" awk '
		/^\+\+\+ / { file = substr($0, 7); next }
		/^--- / { next }
		/^\+/ && $0 ~ ENVIRON["RE"] { plus[file]++; if (!(file in first)) first[file] = substr($0, 2) }
		/^-/ && $0 ~ ENVIRON["RE"] { minus[file]++ }
		END { for (f in plus) if (plus[f] > minus[f]) print "  " f ": " first[f] }' | sort)

if [ -z "$files" ] && [ -z "$added" ]; then
	exit 0
fi

scope=""
case "${TESTS_IN_SCOPE:-}" in 1 | true | yes | on) scope="TESTS_IN_SCOPE is set" ;; esac
if printf '%s\n' "${PR_LABELS:-}" | tr ',' '\n' | sed 's/^[[:blank:]]*//; s/[[:blank:]]*$//' | grep -Fxq -- "$label"; then
	scope="the pull request has the label \"$label\""
fi

{
	if [ -n "$files" ]; then
		echo "check-test-integrity: tests that were already on $base are changed (M) or deleted (D):"
		printf '%s\n' "$files"
	fi
	if [ -n "$added" ]; then
		echo "check-test-integrity: files that were already on $base gained a skip:"
		printf '%s\n' "$added"
	fi
	if [ -n "$scope" ]; then
		echo "allowed: $scope"
	else
		echo "If the task was to change these tests, add the label \"$label\" to the pull request, or run with TESTS_IN_SCOPE=1."
	fi
} >&2
[ -n "$scope" ]
