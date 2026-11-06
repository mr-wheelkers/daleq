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
