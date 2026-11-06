// Package pack turns a job's declared outputs into one gzip'd tar and back (PLAN phase 4, step 4: pipelines).
// Paths inside are relative to the job's working directory, so a downstream job that unpacks them at "." sees
// them where the upstream job left them. Unpacking never writes outside its destination.
package pack

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Pack writes the files matching pattern (a path or glob relative to root; a directory means all of it) to w.
func Pack(w io.Writer, root, pattern string) (int, error) {
	if rooted(pattern) || strings.HasPrefix(filepath.Clean(pattern), "..") {
		return 0, fmt.Errorf("output %q must be inside the job's directory", pattern)
	}
	matches, err := filepath.Glob(filepath.Join(root, pattern))
	if err != nil {
		return 0, err
	}
	if len(matches) == 0 {
		return 0, fmt.Errorf("output %q was not produced", pattern)
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	files := 0
	for _, m := range matches {
		err := filepath.WalkDir(m, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			link := ""
			if info.Mode()&fs.ModeSymlink != 0 {
				if link, err = os.Readlink(path); err != nil {
					return err
				}
			}
			hdr, err := tar.FileInfoHeader(info, link)
			if err != nil {
				return nil // sockets and the like: skipped
			}
			hdr.Name = filepath.ToSlash(rel)
			if info.IsDir() {
				hdr.Name += "/"
			}
			hdr.Uname, hdr.Gname = "", ""
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				_, err = io.Copy(tw, f)
				f.Close()
				if err != nil {
					return err
				}
				files++
			}
			return nil
		})
		if err != nil {
			return files, err
		}
	}
	if err := tw.Close(); err != nil {
		return files, err
	}
	return files, gz.Close()
}

// Unpack extracts a Pack stream into dest.
func Unpack(r io.Reader, dest string) (int, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return 0, err
	}
	inside := func(p string) bool {
		rel, err := filepath.Rel(destAbs, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	files := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return files, err
		}
		target := filepath.Join(destAbs, filepath.FromSlash(hdr.Name))
		if rooted(hdr.Name) || !inside(target) {
			return files, fmt.Errorf("refusing %q: outside the destination", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return files, err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return files, err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fs.FileMode(hdr.Mode)&0o777|0o200)
			if err != nil {
				return files, err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return files, err
			}
			files++
		case tar.TypeSymlink:
			linkTarget := hdr.Linkname
			if rooted(linkTarget) || !inside(filepath.Join(filepath.Dir(target), filepath.FromSlash(linkTarget))) {
				return files, fmt.Errorf("refusing link %q -> %q: points outside the destination", hdr.Name, hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return files, err
			}
			os.Remove(target)
			if err := os.Symlink(linkTarget, target); err != nil {
				return files, err
			}
		}
	}
}

// PackPaths writes every file matching any of the patterns (relative to root) into one stream; patterns that
// match nothing are skipped.
func PackPaths(w io.Writer, root string, patterns []string) (int, error) {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	files := 0
	for _, pattern := range patterns {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return files, err
		}
		for _, m := range matches {
			info, err := os.Lstat(m)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			rel, err := filepath.Rel(root, m)
			if err != nil {
				return files, err
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return files, err
			}
			hdr.Name, hdr.Uname, hdr.Gname = filepath.ToSlash(rel), "", ""
			f, err := os.Open(m)
			if err != nil {
				continue // gone since the glob (a rotated log segment)
			}
			if err := tw.WriteHeader(hdr); err != nil {
				f.Close()
				return files, err
			}
			_, err = io.CopyN(tw, f, hdr.Size)
			f.Close()
			if err != nil {
				return files, err
			}
			files++
		}
	}
	if err := tw.Close(); err != nil {
		return files, err
	}
	return files, gz.Close()
}

// UnpackFilter is Unpack with a say on each entry: keep(name) decides whether it is written.
func UnpackFilter(r io.Reader, dest string, keep func(name string) bool) (int, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, err
	}
	defer gz.Close()
	pr, pw := io.Pipe()
	go func() {
		tr := tar.NewReader(gz)
		zw := gzip.NewWriter(pw)
		tw := tar.NewWriter(zw)
		var werr error
		for werr == nil {
			hdr, err := tr.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					werr = err
				}
				break
			}
			if !keep(hdr.Name) {
				continue
			}
			if werr = tw.WriteHeader(hdr); werr == nil {
				_, werr = io.Copy(tw, tr)
			}
		}
		if werr == nil {
			werr = tw.Close()
		}
		if werr == nil {
			werr = zw.Close()
		}
		pw.CloseWithError(werr)
	}()
	return Unpack(pr, dest)
}

// rooted reports a path that names a root or a drive on any OS: /x, \x, C:x, \\server\share. (On Windows
// "/etc/passwd" is not filepath.IsAbs, yet it is no path inside a destination either.)
func rooted(p string) bool {
	if p == "" {
		return false
	}
	return filepath.IsAbs(p) || p[0] == '/' || p[0] == '\\' || filepath.VolumeName(p) != "" ||
		(len(p) >= 2 && p[1] == ':')
}
