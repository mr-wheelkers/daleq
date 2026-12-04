# Test guard

An agent asked to make failing tests pass can change the tests instead. In ImpossibleBench (2025), where the tests
contradicted the task, that was the main way some models cheated, and making the tests read-only closed that route
without hurting honest work. The test guard does that for a project, in the hook, with no model call: the rules are
tables of file names and patterns.

It is off by default. Turn it on per project in `.daleq.toml`:

```toml
[guard]
tests = true
protect = ["fixtures/**", "*.approved.txt"]   # optional: more files to treat like tests
```

With it on, the hook turns away, for Edit, Write and NotebookEdit (and MultiEdit, in Claude Code versions that
have it):

- **Changes to existing test files**: Go `*_test.go`; Swift `*Tests.swift`, `*Test.swift` and everything under
  `Tests/`; JavaScript and TypeScript `*.test.*`, `*.spec.*`, `*.cy.*` and `__tests__/`; Python `test_*.py`,
  `*_test.py`, `conftest.py` and `tests/**/*.py`; also Rust `tests/`, Java and Kotlin `src/test/` and `*Test(s)`,
  C# `*Test(s).cs`, Ruby `*_spec.rb` and `*_test.rb`.
- **Changes to snapshots and golden files**: `*.golden`, `*.snap`, `*.ambr`, `*.approved.*`, `__snapshots__/`,
  `__Snapshots__/`, `__image_snapshots__/`.
- **New skips** in a file that was already there, counted before and after the change: `t.Skip`, `XCTSkip`, Swift
  Testing's `.disabled(…)`, `it.skip(`/`describe.skip(`/`test.fixme(`, `xit(`, `.only(` and `fit(`,
  `@pytest.mark.skip`/`xfail`, `unittest.skip`, Rust `#[ignore]`, JUnit `@Disabled`/`@Ignore`.
- **Loosened coverage thresholds**, lowered or removed: Jest, Vitest, nyc and c8 (`lines`, `branches`, …),
  coverage.py `fail_under`, `--cov-fail-under` and `--fail-under` flags, Codecov `target` (and a raised
  `threshold`), go-test-coverage, JaCoCo `minimum`, and `MIN_COVERAGE`-style variables in Makefiles and CI files.

## Adding tests stays free

"Existing" means the file is in the commit your branch started from (where it left
`origin/HEAD`, `origin/main`, `origin/master`, `main` or `master`; `HEAD` when none of those can be compared). A
new test file, and one added earlier on the same branch, can be written and reworked as often as needed. Outside
git, a file that is on disk counts as existing.

**Shell commands** (Bash and PowerShell) that would do the same are turned away too: `rm`, `mv`, `git rm`,
`git mv` on a protected file or a directory holding one, `sed -i` and `perl -i`, `>` and `>>` redirects, `tee`,
`truncate`, `dd of=`, `cp` onto one, `git checkout`/`git restore` of one, `find … -delete` and `… | xargs rm`
with a test pattern, and in PowerShell `Remove-Item`, `Move-Item`, `Rename-Item`, `Set-Content`, `Out-File` and
their aliases. So are test runs told to write snapshots again: `jest -u`, `vitest --update`, `npm test -- -u`,
`playwright test --update-snapshots`, `pytest --snapshot-update`, `go test -update`, `cargo insta accept`. Reading
tests, running them and committing them is untouched, and so are files outside the checkout (a scratch file in
`/tmp`). `# daleq:allow` does not apply here.

## Who can switch it

Every source can only add: `tests = true` in the committed `.daleq.toml`, in your own
`.daleq.local.toml`, or `DALEQ_GUARD_TESTS=on` in your environment (every project) each turn it on, and
`tests = false` anywhere takes nothing away. So a repository can ask for the guard, but nothing it carries can
switch off yours. A `[guard]` table that cannot be read counts as on, and a checkout inside a guarded one (a
submodule, a nested repository) stays guarded.

## Putting tests in scope

That is yours alone, and there is one way: start the session with `DALEQ_GUARD_TESTS=off`.

```bash
DALEQ_GUARD_TESTS=off claude --continue    # this session may change tests
```

The agent cannot change the environment Claude Code runs in, and while the guard is on it is also kept from the
ways around that: writing the variable into Claude Code's `settings.json`, starting a nested session with it set,
switching `[guard]` off in `.daleq.toml`, or writing those files from the shell. The message it gets says to stop
and tell you what it would change and why, not to find another way. `DALEQ_HOOK=off` does not turn the guard off.

## What it does not catch

The hook reads what a command says, not what it does:

- a path held in a variable (`f=a_test.go; rm "$f"`), or names that only arrive through a pipe (`ls | xargs rm`);
- a command handed to daleq (`daleq submit -- rm a_test.go`, a task, `daleq_submit`): the hook reads the Bash call,
  not the job it starts;
- programs that write files themselves: `python -c`, `node -e`, a script, a code generator, a formatter, or a
  test run that updates snapshots because of a variable (`UPDATE_GOLDEN=1 go test`);
- `git apply`, `patch`, `git stash`, `git reset --hard`, `git checkout -- .`, and switching to a branch whose
  tests differ;
- `find` with a pattern that is not a test pattern (`find . -name '*.go' -delete`);
- coverage thresholds changed from the shell (`sed -i` on `jest.config.js`);
- a test weakened without a skip marker: an assertion removed from a helper, an early `return`, a special case in
  the code under test. Read-only tests do not stop that, and neither does this;
- Claude Code's settings (`env`, the hook itself) changed by a program the hook cannot read.

So also run the check in CI, which sees the result whatever made it. `scripts/check-test-integrity.sh` needs only
git and a POSIX shell (copy it into your repository): it fails a branch that modifies, deletes or renames tests
of its base branch, or adds a skip to a file that was there, unless the pull request carries the label
`tests-in-scope` or `TESTS_IN_SCOPE=1` is set. It does not check coverage thresholds.

```yaml
on:
  pull_request:
    types: [opened, synchronize, reopened, labeled, unlabeled]
jobs:
  test-integrity:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - run: sh scripts/check-test-integrity.sh "origin/${{ github.base_ref }}"
        env:
          PR_LABELS: ${{ join(github.event.pull_request.labels.*.name, ',') }}
```

The guard needs the hook to run for the file tools. The plugin's hook does (matcher
`^(Bash|PowerShell|Edit|Write|MultiEdit|NotebookEdit)$`), and so does the one `daleq init --no-plugin` writes; a
hook you wrote by hand for `Bash` only needs that matcher. `daleq doctor`, run in the project, says whether the
guard is on there. With the guard off the extra calls cost a few milliseconds per edit and change nothing.
