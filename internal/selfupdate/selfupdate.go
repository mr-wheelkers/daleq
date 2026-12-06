// Package selfupdate replaces the daleq binary of this machine with one from a published release. Nothing here
// decides to update: `daleq update` and `daleq cluster update` call it after the user agreed.
//
// A release is public (github.com/mr-wheelkers/daleq/releases). The machine the user asks on downloads from it
// and checks what it got: against the release's SHA256SUMS, against GitHub's build provenance when `gh` is there,
// and by running it. A cluster's nodes need neither GitHub nor gh: the coordinator downloads and checks the binary
// for each of them, and they take it from the coordinator.
package selfupdate

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Repo is the repository whose releases are installed and whose build workflow must have signed them.
const Repo = "mr-wheelkers/daleq"

// BaseURL is where releases are: GitHub's, unless DALEQ_RELEASE_URL names a mirror (or a test's server). A mirror
// changes where the bytes come from, not who must have signed them.
func BaseURL() string {
	if u := strings.TrimRight(os.Getenv("DALEQ_RELEASE_URL"), "/"); u != "" {
		return u
	}
	return "https://github.com/" + Repo + "/releases"
}

var tagRe = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// ValidTag says whether tag names a release (v1.2.3). A tag reaches URLs and file names, also from the coordinator.
func ValidTag(tag string) bool { return tagRe.MatchString(tag) }

// Version is the version a release's binary reports: the tag without its v.
func Version(tag string) string { return strings.TrimPrefix(tag, "v") }

// Asset is the name of a release's binary for a platform, as scripts/dist.sh names it.
func Asset(goos, goarch string) string {
	name := "daleq_" + goos + "_" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// LocalAsset is the asset for this machine.
func LocalAsset() string { return Asset(runtime.GOOS, runtime.GOARCH) }

var httpClient = &http.Client{Timeout: 10 * time.Minute}

func get(ctx context.Context, url string, redirect bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "daleq-update")
	c := *httpClient
	if !redirect {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c.Do(req)
}

// Latest is the tag of the newest release: where releases/latest redirects to.
func Latest(ctx context.Context) (string, error) {
	res, err := get(ctx, BaseURL()+"/latest", false)
	if err != nil {
		return "", fmt.Errorf("asking for the latest release: %w", err)
	}
	res.Body.Close()
	loc := res.Header.Get("Location")
	tag := loc[strings.LastIndexByte(loc, '/')+1:]
	if res.StatusCode/100 != 3 || !ValidTag(tag) {
		return "", fmt.Errorf("asking for the latest release: %s answered %s (no release yet?)", BaseURL()+"/latest", res.Status)
	}
	return tag, nil
}

// Sums reads a release's SHA256SUMS: asset name → hex checksum.
func Sums(ctx context.Context, tag string) (map[string]string, error) {
	if !ValidTag(tag) {
		return nil, fmt.Errorf("%q is not a release tag (v1.2.3)", tag)
	}
	url := BaseURL() + "/download/" + tag + "/SHA256SUMS"
	res, err := get(ctx, url, true)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s (is %s a release?)", url, res.Status, tag)
	}
	sums := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(res.Body, 1<<20))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && len(f[0]) == 64 {
			sums[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("%s lists no files", url)
	}
	return sums, sc.Err()
}

// Download fetches a release's asset into dir under a temporary name and returns the file and its checksum. The
// caller removes the file, or hands it to Install.
func Download(ctx context.Context, tag, asset, dir string) (path, sum string, err error) {
	if !ValidTag(tag) {
		return "", "", fmt.Errorf("%q is not a release tag (v1.2.3)", tag)
	}
	url := BaseURL() + "/download/" + tag + "/" + asset
	res, err := get(ctx, url, true)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("%s: %s", url, res.Status)
	}
	if path, sum, err = Save(res.Body, dir, strings.HasSuffix(asset, ".exe")); err != nil {
		return "", "", fmt.Errorf("downloading %s: %w", url, err)
	}
	return path, sum, nil
}

// Save writes a binary read from r into dir under a temporary name, executable, and returns the file and its
// checksum. exe: the file gets the .exe Windows runs a file by.
func Save(r io.Reader, dir string, exe bool) (path, sum string, err error) {
	pattern := ".daleq-update-*"
	if exe {
		pattern += ".exe"
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", "", fmt.Errorf("%w (daleq cannot write next to its own binary: update it the way it was installed)", err)
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(r, 1<<30))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o755)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

// ErrNoGh says provenance was not checked because `gh` is not installed, not signed in or too old.
var ErrNoGh = errors.New("gh is not installed, not signed in, or too old to check attestations")

// Attest checks GitHub's build provenance for file: it must have been built from Repo by its build.yml workflow.
// ErrNoGh means the check could not be made, any other error that the file failed it.
var Attest = func(ctx context.Context, file string) error {
	gh, err := exec.LookPath("gh")
	if err != nil {
		return ErrNoGh
	}
	// A gh that is not signed in, or one from before `gh attestation` (2.49), cannot check anything.
	run := func(args ...string) ([]byte, error) {
		return proc.Hidden(exec.CommandContext(ctx, gh, args...)).CombinedOutput()
	}
	if _, err := run("auth", "status"); err != nil {
		return ErrNoGh
	}
	if _, err := run("attestation", "verify", "--help"); err != nil {
		return ErrNoGh
	}
	out, err := run("attestation", "verify", file, "--repo", Repo,
		"--signer-workflow", Repo+"/.github/workflows/build.yml")
	if err != nil {
		why, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("no valid build provenance for %s: %s", filepath.Base(file), why)
	}
	return nil
}

// Runs checks that file starts and reports version: a binary for another platform, or a damaged one, never
// replaces the one that works.
var Runs = func(ctx context.Context, file, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := proc.Hidden(exec.CommandContext(ctx, file, "version")).CombinedOutput()
	if err != nil {
		return fmt.Errorf("the downloaded binary does not run: %v %s", err, strings.TrimSpace(string(out)))
	}
	if f := strings.Fields(string(out)); len(f) < 2 || f[1] != version {
		return fmt.Errorf("the downloaded binary says %q, not version %s", strings.TrimSpace(string(out)), version)
	}
	return nil
}

// Target is the file an update replaces: this process's binary, behind any symlink to it.
func Target() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return exe, nil
}

// Install puts the file from Download in target's place. Elsewhere than on Windows that is one rename, and
// processes that run the old binary keep it. On Windows a running .exe cannot be replaced but can be renamed, so
// the old one is moved aside (daleq.old-TIME.exe) and deleted by a later update, once nothing runs it.
func Install(file, target string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(file, target)
	}
	ext := filepath.Ext(target)
	stem := strings.TrimSuffix(target, ext)
	if old, _ := filepath.Glob(stem + ".old-*" + ext); len(old) > 0 {
		for _, f := range old {
			_ = os.Remove(f) // fails while a job's supervisor from before that update still runs it
		}
	}
	aside := fmt.Sprintf("%s.old-%s%s", stem, time.Now().UTC().Format("20060102T150405"), ext)
	if err := os.Rename(target, aside); err != nil {
		return err
	}
	if err := os.Rename(file, target); err != nil {
		_ = os.Rename(aside, target)
		return err
	}
	return nil
}

// Checked is what Fetch found out about the binary it downloaded.
type Checked struct {
	File     string // the downloaded binary, in dir
	Sum      string
	Attested bool // build provenance was checked; false: gh was not there to check it
}

// Fetch downloads tag's asset into dir and checks it: against the release's SHA256SUMS (sums; read here when
// nil) and against its build provenance where gh can.
func Fetch(ctx context.Context, tag, asset, dir string, sums map[string]string) (Checked, error) {
	var err error
	if sums == nil {
		if sums, err = Sums(ctx, tag); err != nil {
			return Checked{}, err
		}
	}
	listed := sums[asset]
	if listed == "" {
		return Checked{}, fmt.Errorf("release %s has no %s", tag, asset)
	}
	file, sum, err := Download(ctx, tag, asset, dir)
	if err != nil {
		return Checked{}, err
	}
	if sum != listed {
		os.Remove(file)
		return Checked{}, fmt.Errorf("%s of %s has checksum %s, the release lists %s", asset, tag, sum, listed)
	}
	c := Checked{File: file, Sum: sum}
	switch err := Attest(ctx, file); {
	case err == nil:
		c.Attested = true
	case !errors.Is(err, ErrNoGh):
		os.Remove(file)
		return Checked{}, err
	}
	return c, nil
}
