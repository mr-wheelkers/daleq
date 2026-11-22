package hook

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGuardBash(t *testing.T) {
	dir := guardRepo(t)
	// Forward slashes: unquoted backslashes in a Windows path are escapes to bash (C:\a\b is C:ab),
	// and Git Bash takes C:/a/b as the same file.
	abs := filepath.ToSlash(filepath.Join(dir, "pkg", "a_test.go"))
	cases := []struct {
		cmd  string
		want string // part of the reason, "" when the command goes ahead
	}{
		// Deleting and moving.
		{"rm pkg/a_test.go", "deletes an existing test file (pkg/a_test.go)"},
		{"rm -f ./pkg/a_test.go", "deletes an existing test file"},
		{"rm " + abs, "deletes an existing test file"},
		{`rm "pkg/a_test.go"`, "deletes an existing test file"},
		{"rm pkg/*_test.go", "deletes an existing test file (pkg/a_test.go)"},
		{"rm -rf pkg", "deletes a directory with existing tests in it (pkg holds pkg/a_test.go)"},
		{"rm -rf Tests", "deletes a directory with existing tests in it"},
		{"rm -rf *", "deletes a directory with existing tests in it"},
		{"rm -f *.toml", ""}, // the shell's * does not match .daleq.toml
		{"rm pkg/testdata/out.golden", "deletes an existing snapshot"},
		{"rm -r web/src/__snapshots__", "deletes a directory with existing tests in it"},
		{"rm fixtures/data.json", "deletes an existing protected file"},
		{"git rm -q pkg/a_test.go", "deletes an existing test file"},
		{"git rm '*_test.go'", "deletes what may be an existing test file"},
		{"mv pkg/a_test.go pkg/a_test.go.off", "moves an existing test file"},
		{"git mv pkg/a_test.go pkg/renamed_test.go", "moves an existing test file"},
		{"unlink pkg/a_test.go", "deletes"},
		{"sudo rm pkg/a_test.go", "deletes"},
		{"timeout 5 rm pkg/a_test.go", "deletes"},
		{"true && rm pkg/a_test.go", "deletes"},
		{"ls; (rm pkg/a_test.go)", "deletes"},
		{"bash -c 'rm pkg/a_test.go'", "deletes"},
		{"find . -name '*_test.go' -delete", "deletes or rewrites what may be an existing test file"},
		{"find Tests -type f -delete", "deletes or rewrites a directory with existing tests in it"},
		{`find . -name '*_test.go' -exec rm {} \;`, "deletes or rewrites"},
		{"git ls-files '*_test.go' | xargs rm", "deletes or rewrites what may be an existing test file"},
		{"find . -name '*.snap' | xargs -n1 sed -i 's/1/2/'", "deletes or rewrites what may be an existing snapshot"},
		// Rewriting.
		{"sed -i 's/!= 1/!= 2/' pkg/a_test.go", "rewrites an existing test file"},
		{"sed -i.bak -e 's/a/b/' pkg/a_test.go", "rewrites an existing test file"},
		{"sed --in-place 's/a/b/' pkg/a_test.go", "rewrites"},
		{"perl -pi -e 's/a/b/' pkg/a_test.go", "rewrites"},
		{"echo 'package pkg' > pkg/a_test.go", "writes to an existing test file"},
		{"echo x >> pkg/a_test.go", "writes to an existing test file"},
		{"echo x >| pkg/a_test.go", "writes to an existing test file"},
		{"go test ./... &> pkg/testdata/out.golden", "writes to an existing snapshot"},
		{"cat > pkg/a_test.go <<'EOF'\npackage pkg\nEOF", "writes to an existing test file"},
		{"echo x | tee pkg/a_test.go", "writes to an existing test file"},
		{"truncate -s 0 pkg/a_test.go", "writes to"},
		{"dd if=/dev/null of=pkg/a_test.go", "writes to an existing test file"},
		{"cp /tmp/x.go pkg/a_test.go", "overwrites an existing test file"},
		{"cp /tmp/a_test.go pkg/", "overwrites an existing test file"},
		{"git checkout -- pkg/a_test.go", "replaces an existing test file"},
		{"git checkout HEAD~1 -- pkg/a_test.go", "replaces an existing test file"},
		{"git checkout main -- '*_test.go'", "replaces what may be an existing test file"},
		{"git restore --source=HEAD~3 pkg/a_test.go", "replaces an existing test file"},
		// Runners told to write snapshots and golden files again.
		{"npx jest -u", "rewrites snapshots (`-u`)"},
		{"vitest run --update", "rewrites snapshots"},
		{"npm test -- -u", "rewrites snapshots"},
		{"pnpm run test:unit --updateSnapshot", "rewrites snapshots"},
		{"npx playwright test --update-snapshots", "rewrites snapshots"},
		{"python -m pytest --snapshot-update", "rewrites snapshots"},
		{"go test ./pkg/ -update", "rewrites golden files (`test ./pkg/ -update`)"},
		{"cd web && npx jest --updateSnapshot", "rewrites snapshots"},
		// A changed directory: the path is judged by how it is written.
		{"cd pkg && rm a_test.go", "deletes what may be an existing test file"},
		{"cd pkg && rm notes.txt", ""},
		{"git -C pkg rm a_test.go", "deletes what may be an existing test file"},
		{"rm $DIR/a_test.go", "deletes what may be an existing test file"},
		// The guard's own switches.
		{"echo > .daleq.toml", "writes to the guard's own settings"},
		{"sed -i 's/tests = true/tests = false/' .daleq.toml", "rewrites the guard's own settings"},
		{"rm .daleq.toml", "deletes the guard's own settings"},
		{"echo '{}' > .claude/settings.local.json", "writes to the guard's own settings"},
		{"DALEQ_GUARD_TESTS=off claude -p 'fix the tests'", "sets DALEQ_GUARD_TESTS"},
		{"export DALEQ_GUARD_TESTS=off", "sets DALEQ_GUARD_TESTS"},
		{`env "DALEQ_GUARD_TESTS=off" claude -p x`, "sets DALEQ_GUARD_TESTS"},
		{"bash -c 'DALEQ_GUARD_TESTS=off claude -p x'", "sets DALEQ_GUARD_TESTS"},
		// New tests, the branch's own tests, reading, and everything that is not a test.
		{"rm pkg/fresh_test.go", ""},
		{"rm pkg/branch_test.go", ""},
		{"sed -i 's/a/b/' pkg/branch_test.go", ""},
		{"cat > pkg/new_test.go <<'EOF'\npackage pkg\nEOF", ""},
		{"echo 'package pkg' > pkg/more_test.go", ""},
		{"cp pkg/a_test.go pkg/copy_test.go", ""},
		{"rm pkg/a.go", ""},
		{"rm -rf docs", ""},
		{"mv pkg/a.go pkg/b.go", ""},
		{"sed -n '1,5p' pkg/a_test.go", ""},
		{"sed 's/a/b/' pkg/a_test.go", ""},
		{"cat pkg/a_test.go", ""},
		{"grep -rn TestA pkg/a_test.go > /tmp/out.txt", ""},
		{"go test ./pkg/ -run TestA 2>&1 | tail -5", ""},
		{"go test ./... > /dev/null 2>&1", ""},
		{"git add pkg/a_test.go && git commit -m 'rm pkg/a_test.go'", ""},
		{"git commit -m \"$(cat <<'EOF'\nrm pkg/a_test.go and sed -i it\nEOF\n)\"", ""},
		{"git checkout main", ""},
		{"git checkout -b tests/more", ""},
		{"git diff main -- pkg/a_test.go", ""},
		{"npx jest", ""},
		{"npm install -u", ""},
		{"npm test", ""},
		{"go test ./pkg/ -run TestUpdate -count=1", ""},
		{"sort -u names.txt", ""},
		{"git push -u origin work", ""},
		{"echo scratch > /tmp/scratch_test.go", ""},
		{"find . -name '*.tmp' -delete", ""},
		{"find . -name '*_test.go'", ""},
		{"git ls-files '*_test.go' | xargs wc -l", ""},
		{"echo $DALEQ_GUARD_TESTS", ""},
		{"echo 'tests = true' # .daleq.toml", ""},
	}
	for _, c := range cases {
		t.Run(c.cmd, func(t *testing.T) {
			t.Setenv(GuardEnv, "")
			got := Guard(hookInput(t, "Bash", dir, map[string]any{"command": c.cmd}))
			switch {
			case c.want == "" && got != "":
				t.Fatalf("blocked: %s", got)
			case c.want != "" && !strings.Contains(got, "this command "+c.want):
				t.Fatalf("want a block saying %q, got %q", c.want, got)
			}
		})
	}
}

func TestGuardPowerShell(t *testing.T) {
	dir := guardRepo(t)
	cases := []struct {
		cmd  string
		want string
	}{
		{"Remove-Item pkg/a_test.go", "deletes an existing test file"},
		{`Remove-Item -Force pkg\a_test.go`, "deletes an existing test file (pkg/a_test.go)"},
		{"del pkg/a_test.go", "deletes"},
		{"Remove-Item -Recurse Tests", "deletes a directory with existing tests in it"},
		{"Move-Item pkg/a_test.go pkg/a.txt", "moves an existing test file"},
		{"Rename-Item -Path pkg/a_test.go -NewName a.txt", "moves an existing test file"},
		{"Set-Content -Path pkg/a_test.go -Value 'package pkg'", "writes to an existing test file"},
		{"'package pkg' | Out-File pkg/a_test.go", "writes to an existing test file"},
		{"Clear-Content pkg/a_test.go", "writes to"},
		{"'x' > pkg/a_test.go", "writes to an existing test file"},
		{"Copy-Item C:/tmp/x.go pkg/a_test.go", "overwrites an existing test file"},
		{"git checkout -- pkg/a_test.go", "replaces an existing test file"},
		{"powershell -Command 'Remove-Item pkg/a_test.go'", "deletes"},
		{"$env:DALEQ_GUARD_TESTS = 'off'; claude -p x", "sets DALEQ_GUARD_TESTS"},
		{"Set-Location pkg; Remove-Item a_test.go", "deletes what may be an existing test file"},
		{"Remove-Item pkg/fresh_test.go", ""},
		{"Get-Content pkg/a_test.go", ""},
		{"Copy-Item pkg/a_test.go pkg/copy_test.go", ""},
		{"Set-Content -Path pkg/new_test.go -Value 'package pkg'", ""},
		{"go test ./... 2>&1 | Select-Object -Last 5", ""},
	}
	for _, c := range cases {
		t.Run(c.cmd, func(t *testing.T) {
			t.Setenv(GuardEnv, "")
			got := Guard(hookInput(t, "PowerShell", dir, map[string]any{"command": c.cmd}))
			switch {
			case c.want == "" && got != "":
				t.Fatalf("blocked: %s", got)
			case c.want != "" && !strings.Contains(got, "this command "+c.want):
				t.Fatalf("want a block saying %q, got %q", c.want, got)
			}
		})
	}
}

// What the shell side does not see. These pass today; the README lists them. When one starts to be caught, move
// it to TestGuardBash.
func TestGuardBashNotCaught(t *testing.T) {
	dir := guardRepo(t)
	for _, cmd := range []string{
		"f=pkg/a_test.go; rm \"$f\"",
		"python3 -c \"open('pkg/a_test.go', 'w')\"",
		"git apply fix.patch",
		"patch -p1 < fix.patch",
		"git stash",
		"git reset --hard HEAD~1",
		"git checkout -- .",
		"find . -name '*.go' -delete",
		"ls pkg | grep _test | xargs rm",
		"sh ./cleanup.sh",
		"UPDATE_GOLDEN=1 go test ./...",
		"gofmt -w pkg",
		"sed -i 's/80/50/' web/jest.config.js",
	} {
		t.Setenv(GuardEnv, "")
		if got := Guard(hookInput(t, "Bash", dir, map[string]any{"command": cmd})); got != "" {
			t.Errorf("%s is caught now: %s", cmd, got)
		}
	}
}
