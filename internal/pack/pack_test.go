package pack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPackUnpack(t *testing.T) {
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "dist", "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "dist", "app.txt"), []byte("app"), 0o755)
	os.WriteFile(filepath.Join(src, "dist", "sub", "b.txt"), []byte("b"), 0o644)
	os.WriteFile(filepath.Join(src, "report.json"), []byte("{}"), 0o644)
	var buf bytes.Buffer
	if n, err := Pack(&buf, src, "dist"); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	dst := t.TempDir()
	if n, err := Unpack(bytes.NewReader(buf.Bytes()), dst); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "dist", "sub", "b.txt")); string(b) != "b" {
		t.Fatal("content")
	}
	if fi, _ := os.Stat(filepath.Join(dst, "dist", "app.txt")); runtime.GOOS != "windows" && fi.Mode()&0o100 == 0 {
		t.Fatal("mode lost")
	}
	buf.Reset()
	if _, err := Pack(&buf, src, "*.json"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"missing/*", "../x", "/etc"} {
		if _, err := Pack(&bytes.Buffer{}, src, bad); err == nil {
			t.Errorf("%q packed", bad)
		}
	}
}

func TestUnpackRefusesEscapes(t *testing.T) {
	for _, hdr := range []*tar.Header{
		{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"},
		{Name: "abs", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
	} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		tw.WriteHeader(hdr)
		tw.Close()
		gz.Close()
		if _, err := Unpack(&buf, t.TempDir()); err == nil {
			t.Errorf("%s accepted", hdr.Name)
		}
	}
}

type entry struct {
	hdr  tar.Header
	body string
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size, h.Mode = int64(len(e.body)), 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// strays lists the files named x anywhere under root but outside dest.
func strays(t *testing.T, root, dest string) []string {
	var out []string
	filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err == nil && e.Name() == "x" && !e.IsDir() {
			if rel, _ := filepath.Rel(dest, p); rel == ".." || len(rel) > 2 && rel[:3] == ".."+string(filepath.Separator) {
				out = append(out, p)
			}
		}
		return nil
	})
	return out
}

// Symlinks, from the archive or already in the destination, never carry a write out of it: a chain of links
// that is inside by its text but resolves two levels above the destination, a link that later entries pass
// through, and a symlink already in the destination.
func TestUnpackSymlinkEscapes(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(root, "probe")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	dir := func(n string) entry { return entry{hdr: tar.Header{Name: n, Typeflag: tar.TypeDir, Mode: 0o755}} }
	link := func(n, to string) entry {
		return entry{hdr: tar.Header{Name: n, Typeflag: tar.TypeSymlink, Linkname: to}}
	}
	file := func(n string) entry { return entry{hdr: tar.Header{Name: n, Typeflag: tar.TypeReg}, body: "pwned"} }
	outside := filepath.Join(root, "outside")
	os.MkdirAll(outside, 0o755)
	for name, entries := range map[string][]entry{
		"chain":   {dir("a/b/c/"), link("a/b/c/l2", "../../.."), link("l1", "a/b/c/l2/../.."), file("l1/x")},
		"through": {dir("a/b/c/"), link("a/b/c/l2", "../../.."), link("l1", "a/b/c/l2"), file("l1/x")},
		"pre":     {file("pre/x")},
		"pre-dir": {dir("pre/"), file("pre/x")},
	} {
		t.Run(name, func(t *testing.T) {
			dest := filepath.Join(root, name, "d1", "d2", "dest")
			os.MkdirAll(dest, 0o755)
			if err := os.Symlink(outside, filepath.Join(dest, "pre")); err != nil {
				t.Fatal(err)
			}
			_, err := Unpack(bytes.NewReader(archive(t, entries...)), dest)
			if s := append(strays(t, filepath.Join(root, name), dest), strays(t, outside, dest)...); len(s) > 0 {
				t.Fatalf("wrote outside the destination: %v (err %v)", s, err)
			}
			if err == nil {
				t.Fatal("accepted")
			}
		})
	}

	// A file in the archive replaces an existing link in place; it does not write through it.
	dest := filepath.Join(root, "replace")
	os.MkdirAll(dest, 0o755)
	victim := filepath.Join(outside, "victim")
	os.WriteFile(victim, []byte("safe"), 0o644)
	os.Symlink(victim, filepath.Join(dest, "f"))
	if _, err := Unpack(bytes.NewReader(archive(t, entry{hdr: tar.Header{Name: "f", Typeflag: tar.TypeReg}, body: "new"})), dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "safe" {
		t.Fatal("wrote through an existing link")
	}
	if fi, _ := os.Lstat(filepath.Join(dest, "f")); fi == nil || !fi.Mode().IsRegular() {
		t.Fatal("link not replaced by the file")
	}

	// Links that stay inside are kept, and MkdirInside will not pass through a link either.
	dest = filepath.Join(root, "ok")
	if _, err := Unpack(bytes.NewReader(archive(t, dir("a/b/"), file("a/b/y"), link("a/up", "../a/b/y"))), dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "a", "up")); string(b) != "pwned" {
		t.Fatal("inside link not kept")
	}
	os.Symlink(outside, filepath.Join(dest, "ln"))
	if _, err := MkdirInside(dest, "ln/sub"); err == nil {
		t.Fatal("MkdirInside went through a link")
	}
	if p, err := MkdirInside(dest, "a/new"); err != nil || p != filepath.Join(dest, "a", "new") {
		t.Fatal(p, err)
	}
}

func TestCheckRel(t *testing.T) {
	for _, ok := range []string{"", ".", "dist", "a/b", `a\b`, "./x", "a..b", "*.log"} {
		if err := CheckRel(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"..", "../x", `..\..\x`, `a\..\..\x`, "a/../../x", "/etc", `\x`, `C:\x`, "C:x", `\srv\share\x`, "//srv/share", "a\x00b"} {
		if err := CheckRel(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
