package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// release serves what a GitHub release does: a redirect from /latest to its tag, SHA256SUMS and the assets.
func release(t *testing.T, tag string, assets map[string]string) {
	t.Helper()
	var sums strings.Builder
	for name, body := range assets {
		h := sha256.Sum256([]byte(body))
		sums.WriteString(hex.EncodeToString(h[:]) + "  " + name + "\n")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("/download/"+tag+"/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/download/"+tag+"/")
		switch body, ok := assets[name]; {
		case name == "SHA256SUMS":
			w.Write([]byte(sums.String()))
		case ok:
			w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("DALEQ_RELEASE_URL", srv.URL+"/")
}

func noGh(t *testing.T) {
	t.Helper()
	old := Attest
	Attest = func(context.Context, string) error { return ErrNoGh }
	t.Cleanup(func() { Attest = old })
}

func sumOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestLatestAndSums(t *testing.T) {
	release(t, "v9.8.7", map[string]string{"daleq_linux_amd64": "linux", "daleq_windows_amd64.exe": "windows"})
	ctx := context.Background()
	if tag, err := Latest(ctx); err != nil || tag != "v9.8.7" {
		t.Fatalf("%q %v", tag, err)
	}
	sums, err := Sums(ctx, "v9.8.7")
	if err != nil || sums["daleq_linux_amd64"] != sumOf("linux") || sums["daleq_windows_amd64.exe"] != sumOf("windows") {
		t.Fatalf("%v %v", sums, err)
	}
	if _, err := Sums(ctx, "v1.0.0"); err == nil {
		t.Error("a release that does not exist has sums")
	}
	// A tag reaches URLs and file names, also from another machine: only a release's name is one.
	for _, tag := range []string{"", "latest", "v1.2", "v1.2.3/../x", "1.2.3", "v1.2.3-rc1", "v1.2.3\n"} {
		if ValidTag(tag) {
			t.Errorf("%q passes for a tag", tag)
		}
		if _, err := Sums(ctx, tag); err == nil {
			t.Errorf("Sums(%q) asked the server", tag)
		}
		if _, _, err := Download(ctx, tag, "daleq_linux_amd64", t.TempDir()); err == nil {
			t.Errorf("Download(%q) asked the server", tag)
		}
	}
	if Asset("windows", "arm64") != "daleq_windows_arm64.exe" || Asset("darwin", "arm64") != "daleq_darwin_arm64" || Version("v1.2.3") != "1.2.3" {
		t.Error("asset names or versions changed: they are scripts/dist.sh's")
	}
}

func TestFetchChecksWhatItDownloads(t *testing.T) {
	release(t, "v9.8.7", map[string]string{"daleq_linux_amd64": "the binary"})
	noGh(t)
	ctx := context.Background()
	dir := t.TempDir()
	left := func() int {
		e, _ := os.ReadDir(dir)
		return len(e)
	}

	c, err := Fetch(ctx, "v9.8.7", "daleq_linux_amd64", dir, nil, sumOf("the binary"))
	if err != nil || c.Sum != sumOf("the binary") || c.Attested {
		t.Fatalf("%+v %v", c, err)
	}
	if data, _ := os.ReadFile(c.File); string(data) != "the binary" || filepath.Dir(c.File) != dir {
		t.Fatalf("%s: %q", c.File, data)
	}
	os.Remove(c.File)

	// The coordinator named another checksum than the release lists: nothing is downloaded.
	if _, err := Fetch(ctx, "v9.8.7", "daleq_linux_amd64", dir, nil, sumOf("something else")); err == nil || !strings.Contains(err.Error(), "the coordinator named") {
		t.Errorf("a checksum the coordinator did not name: %v", err)
	}
	// The download is not what SHA256SUMS lists.
	if _, err := Fetch(ctx, "v9.8.7", "daleq_linux_amd64", dir, map[string]string{"daleq_linux_amd64": sumOf("as listed")}, ""); err == nil || !strings.Contains(err.Error(), "the release lists") {
		t.Errorf("a damaged download: %v", err)
	}
	if _, err := Fetch(ctx, "v9.8.7", "daleq_plan9_mips", dir, nil, ""); err == nil || !strings.Contains(err.Error(), "has no daleq_plan9_mips") {
		t.Errorf("a platform without a binary: %v", err)
	}
	// Build provenance that does not hold stops it; provenance that holds is noted.
	Attest = func(context.Context, string) error { return errors.New("no valid build provenance") }
	if _, err := Fetch(ctx, "v9.8.7", "daleq_linux_amd64", dir, nil, ""); err == nil || !strings.Contains(err.Error(), "provenance") {
		t.Errorf("a binary without provenance: %v", err)
	}
	if n := left(); n != 0 {
		t.Errorf("%d refused downloads were left in the folder", n)
	}
	Attest = func(context.Context, string) error { return nil }
	if c, err := Fetch(ctx, "v9.8.7", "daleq_linux_amd64", dir, nil, ""); err != nil || !c.Attested {
		t.Errorf("%+v %v", c, err)
	}
}

func TestInstallReplacesTheBinary(t *testing.T) {
	dir := t.TempDir()
	name := "daleq"
	if runtime.GOOS == "windows" {
		name = "daleq.exe"
	}
	target := filepath.Join(dir, name)
	for i, body := range []string{"second", "third"} {
		if i == 0 {
			if err := os.WriteFile(target, []byte("first"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		file := filepath.Join(dir, ".daleq-update-1"+filepath.Ext(name))
		if err := os.WriteFile(file, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Install(file, target); err != nil {
			t.Fatal(err)
		}
		if data, _ := os.ReadFile(target); string(data) != body {
			t.Fatalf("after update %d the binary is %q", i+1, data)
		}
		if _, err := os.Stat(file); err == nil {
			t.Error("the download is still there")
		}
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// Windows keeps the binary that was running, under another name, and a later update deletes the one before.
	want := 1
	if runtime.GOOS == "windows" {
		want = 2
	}
	if len(names) != want {
		t.Errorf("the folder has %v", names)
	}
}

func TestRunsRefusesWhatIsNotThatVersion(t *testing.T) {
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk.exe")
	os.WriteFile(junk, []byte("not a program"), 0o755)
	if err := Runs(context.Background(), junk, "1.2.3"); err == nil {
		t.Error("a file that is no program passed")
	}
	// A program that runs and answers `version` with something else than "daleq 1.2.3 …".
	other, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go on PATH")
	}
	if err := Runs(context.Background(), other, "1.2.3"); err == nil || !strings.Contains(err.Error(), "not version 1.2.3") {
		t.Errorf("another program passed for daleq 1.2.3: %v", err)
	}
}
