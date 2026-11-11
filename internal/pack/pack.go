// Package pack turns a job's declared outputs into one gzip'd tar and back (PLAN phase 4, step 4: pipelines).
// Paths inside are relative to the job's working directory, so a downstream job that unpacks them at "." sees
// them where the upstream job left them. Unpacking never writes outside its destination.
package pack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Pack writes the files matching pattern (a path or glob relative to root; a directory means all of it) to w.
func Pack(w io.Writer, root, pattern string) (int, error) {
	if pattern == "" || CheckRel(pattern) != nil {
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
			if sniffExec && info.Mode().IsRegular() && looksExecutable(path) {
				hdr.Mode |= 0o755 // Windows keeps no exec bit: a Linux binary built here must still run there
			}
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
//
// No entry is written outside dest, whatever the archive or dest already holds: names with a root, a drive or a
// ".." segment are refused, every directory on the way to an entry must be a real directory (a symlink, a junction
// or anything else is refused, never traversed), an existing file or link at an entry's path is replaced rather
// than written through, and files are created exclusively. Symlinks in the archive are kept, but only when their
// target stays inside dest by its text alone (relative, any ".." only at the start), and no later entry may pass
// through them.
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
	if err := os.MkdirAll(destAbs, 0o755); err != nil {
		return 0, err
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
		if CheckRel(hdr.Name) != nil {
			return files, fmt.Errorf("refusing %q: outside the destination", hdr.Name)
		}
		parts := segments(hdr.Name)
		if len(parts) == 0 {
			continue // "." or "./": the destination itself
		}
		parent, err := mkdirsInside(destAbs, parts[:len(parts)-1])
		if err != nil {
			return files, fmt.Errorf("refusing %q: %w", hdr.Name, err)
		}
		target := filepath.Join(parent, parts[len(parts)-1])
		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, err := mkdirsInside(parent, parts[len(parts)-1:]); err != nil {
				return files, fmt.Errorf("refusing %q: %w", hdr.Name, err)
			}
		case tar.TypeReg:
			if err := clearForFile(target); err != nil {
				return files, fmt.Errorf("refusing %q: %w", hdr.Name, err)
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(hdr.Mode)&0o777|0o200)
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
			if !linkInside(hdr.Linkname, len(parts)-1) {
				return files, fmt.Errorf("refusing link %q -> %q: points outside the destination", hdr.Name, hdr.Linkname)
			}
			if err := clearForFile(target); err != nil {
				return files, fmt.Errorf("refusing %q: %w", hdr.Name, err)
			}
			if err := os.Symlink(filepath.FromSlash(hdr.Linkname), target); err != nil {
				return files, err
			}
		}
	}
}

// MkdirInside makes the directories of rel (a path checked by CheckRel) under root, refusing to pass through
// anything that is not a real directory, and returns the result. A destination for Unpack that is not root
// itself goes through it, so a symlink already in root cannot send the unpack elsewhere.
func MkdirInside(root, rel string) (string, error) {
	if err := CheckRel(rel); err != nil {
		return "", err
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		return "", err
	}
	return mkdirsInside(rootAbs, segments(rel))
}

// mkdirsInside walks the named directories down from base, creating the missing ones; every existing one must be
// a plain directory, not a symlink or another reparse point.
func mkdirsInside(base string, names []string) (string, error) {
	cur := base
	for _, n := range names {
		cur = filepath.Join(cur, n)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return "", err
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if fi.Mode().Type() != fs.ModeDir {
			return "", fmt.Errorf("%s is not a plain directory", cur)
		}
	}
	return cur, nil
}

// clearForFile removes what is at path so a file or link can be created there: a file or a symlink (the link
// itself, never what it points to). A directory is left alone and refused.
func clearForFile(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory", path)
	}
	return os.Remove(path)
}

// linkInside reports whether a symlink target, for a link depth directories below the destination, stays inside
// it by its text: relative, ".." only as leading segments and no more of them than depth. Since every directory
// Unpack walks is a real one, the leading ".." go up through real directories, and what follows only goes down.
func linkInside(target string, depth int) bool {
	if target == "" || rooted(target) || strings.ContainsRune(target, 0) {
		return false
	}
	up, down := 0, false
	for _, s := range strings.FieldsFunc(target, isSep) {
		switch {
		case s == ".":
		case s == "..":
			if down {
				return false
			}
			up++
		default:
			down = true
		}
	}
	return up <= depth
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

// CheckRel checks that p (a path from another machine, with either separator) names something inside a
// directory on every OS: no root, drive or UNC prefix, no ".." segment, no NUL. "" and "." are the directory
// itself.
func CheckRel(p string) error {
	if rooted(p) || strings.ContainsRune(p, 0) {
		return fmt.Errorf("%q is not a relative path", p)
	}
	for _, s := range strings.FieldsFunc(p, isSep) {
		if s == ".." {
			return fmt.Errorf("%q leaves its directory", p)
		}
	}
	return nil
}

// segments splits a path checked by CheckRel into its names, dropping empty and "." ones.
func segments(p string) []string {
	var out []string
	for _, s := range strings.FieldsFunc(p, isSep) {
		if s != "." {
			out = append(out, s)
		}
	}
	return out
}

func isSep(r rune) bool { return r == '/' || r == '\\' }

// rooted reports a path that names a root or a drive on any OS: /x, \x, C:x, \\server\share. (On Windows
// "/etc/passwd" is not filepath.IsAbs, yet it is no path inside a destination either.)
func rooted(p string) bool {
	if p == "" {
		return false
	}
	return filepath.IsAbs(p) || p[0] == '/' || p[0] == '\\' || filepath.VolumeName(p) != "" ||
		(len(p) >= 2 && p[1] == ':')
}

// sniffExec: the file system keeps no exec bit (Windows), so Pack marks executables by their content.
var sniffExec = runtime.GOOS == "windows"

// looksExecutable reports whether a file starts like a program another OS would run: an ELF or Mach-O binary, or a
// script with a #! line.
func looksExecutable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [4]byte
	n, _ := io.ReadFull(f, b[:])
	h := b[:n]
	switch {
	case bytes.HasPrefix(h, []byte("#!")), bytes.Equal(h, []byte("\x7fELF")):
		return true
	case n == 4:
		switch binary.BigEndian.Uint32(h) {
		case 0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe, 0xcafebabe: // Mach-O 32/64, either byte order; universal
			return true
		}
	}
	return false
}
