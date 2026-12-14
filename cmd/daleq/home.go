package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/disks"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/service"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// homeCmd shows daleq's folder, lists the disks it could go on, or moves it.
func homeCmd(paths store.Paths, source string, args []string, stdout io.Writer) (int, error) {
	asJSON := false
	var rest []string
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			rest = append(rest, a)
		}
	}
	switch {
	case len(rest) == 0:
		free, total, _ := disks.Free(existing(paths.Root))
		if asJSON {
			return 0, printJSON(stdout, map[string]any{"home": paths.Root, "source": source, "free_bytes": free, "total_bytes": total})
		}
		fmt.Fprintf(stdout, "%s (%s)\n", paths.Root, source)
		if total > 0 {
			fmt.Fprintf(stdout, "its disk: %s free of %s\n", disks.GB(free), disks.GB(total))
		}
		return 0, nil
	case len(rest) == 1 && rest[0] == "--disks":
		list := disks.List()
		if asJSON {
			type disk struct {
				disks.Disk
				Suggest string `json:"suggest"`
			}
			out := []disk{}
			for _, d := range list {
				out = append(out, disk{d, suggestedFolder(d, paths.Root)})
			}
			return 0, printJSON(stdout, out)
		}
		for _, d := range list {
			note := ""
			if d.Removable {
				note = "  (external: daleq stops while it is not connected)"
			}
			fmt.Fprintf(stdout, "%-30s %10s free of %-10s → %s%s\n", d.Mount, disks.GB(d.Free), disks.GB(d.Total), suggestedFolder(d, paths.Root), note)
		}
		return 0, nil
	case len(rest) == 1 && !strings.HasPrefix(rest[0], "-"):
		return moveHome(paths, source, rest[0], stdout)
	}
	return 64, usageError{"usage: daleq home [--json] | daleq home --disks [--json] | daleq home PATH"}
}

// existing is path, or its nearest parent that exists.
func existing(path string) string {
	for {
		if _, err := os.Stat(path); err == nil || filepath.Dir(path) == path {
			return path
		}
		path = filepath.Dir(path)
	}
}

// suggestedFolder is where daleq's folder would go on a disk: the current one if it is there, else daleq at the
// top of the disk (the default place on the disk of the user's home).
func suggestedFolder(d disks.Disk, current string) string {
	_, _, cur, _ := disks.Space(existing(current))
	if _, _, id, err := disks.Space(d.Mount); err == nil && id == cur {
		return current
	}
	home, _ := os.UserHomeDir()
	if d.Mount == home {
		return store.BaseRoot()
	}
	return filepath.Join(d.Mount, "daleq")
}

// notMoved are what a move leaves out, and deletes: caches that fill again by themselves, and the old log.
var notMoved = map[string]bool{"blobs": true, "repos": true, "work": true, "builds": true, "build-output": true,
	"daemon.pid": true, "daleq.sock": true, movingMarker: true}

// stays are files of the per-OS state directory that belong there whichever folder daleq uses: the note of where
// the folder is, the daemon lock, and the Windows service's launcher.
var stays = map[string]bool{"home.path": true, "daemon.lock": true, "daleq-service.cmd": true}

// movingMarker is in a folder daleq is moving its home to, until the move is done: a move that was interrupted
// can then be finished by running it again.
const movingMarker = ".daleq-moving"

// moveHome makes dest daleq's folder: it stops the daemon, moves the home there and writes the new place down where
// every daleq process looks. Nothing may be running.
func moveHome(paths store.Paths, source, dest string, stdout io.Writer) (int, error) {
	from := paths.Root
	if source == store.FromEnv {
		return 4, errors.New("DALEQ_HOME is set, and it decides where daleq's folder is: change it there, or unset it first")
	}
	if pinned, file := service.Default().PinsHome(); pinned {
		return 4, fmt.Errorf("the daleq service sets DALEQ_HOME (%s): `daleq service uninstall`, move the folder, then "+
			"`daleq service install` again", file)
	}
	to, err := filepath.Abs(dest)
	if err != nil {
		return 64, err
	}
	to = filepath.Clean(to)
	if real, err := filepath.EvalSymlinks(filepath.Dir(to)); err == nil {
		to = filepath.Join(real, filepath.Base(to))
	}
	realFrom := from
	if r, err := filepath.EvalSymlinks(from); err == nil {
		realFrom = r
	}
	if to == realFrom {
		fmt.Fprintf(stdout, "daleq's folder is %s already\n", from)
		return 0, nil
	}
	if within(to, realFrom) || within(realFrom, to) {
		return 4, fmt.Errorf("%s and %s are inside one another", to, from)
	}
	if fi, err := os.Stat(filepath.Dir(to)); err != nil || !fi.IsDir() {
		return 4, fmt.Errorf("%s does not exist: is its disk connected?", filepath.Dir(to))
	}
	resuming := false
	if entries, err := os.ReadDir(to); err == nil && !emptyFor(to, entries) {
		marker, _ := os.ReadFile(filepath.Join(to, movingMarker))
		if strings.TrimSpace(string(marker)) != from {
			return 4, fmt.Errorf("%s is not empty: daleq's folder must be a new or empty folder, so that cleaning it up "+
				"never touches files of yours", to)
		}
		resuming = true
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 4, err
	}
	if n := runningJobs(paths); n > 0 {
		return 4, fmt.Errorf("%d job(s) are running in %s: wait for them, or cancel them, then move it", n, from)
	}
	if err := os.MkdirAll(to, 0o700); err != nil {
		return 4, err
	}
	if !resuming {
		if err := checkFolder(to); err != nil {
			os.Remove(to)
			return 4, err
		}
		if err := os.WriteFile(filepath.Join(to, movingMarker), []byte(from+"\n"), 0o600); err != nil {
			return 4, err
		}
	}
	release, err := quiesce(paths)
	if err != nil {
		return 4, err
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	if n := runningJobs(paths); n > 0 { // one may have started before the daemon stopped
		return 4, fmt.Errorf("%d job(s) started in %s meanwhile: wait for them, then move it again", n, from)
	}
	moved, dropped, err := transfer(from, to)
	if err != nil {
		return 4, fmt.Errorf("moving %s to %s: %w (run `daleq home %s` again to finish)", from, to, err, to)
	}
	base := store.BaseRoot()
	if to == base {
		err = os.Remove(store.PointerFile(base))
	} else {
		err = store.WriteFileAtomic(store.PointerFile(base), []byte(to+"\n"))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 4, fmt.Errorf("writing down the new folder: %w (run `daleq home %s` again to finish)", err, to)
	}
	_ = os.Remove(filepath.Join(to, movingMarker))
	release()
	released = true
	if from != base { // a folder chosen before: nothing of it is left to keep
		_ = os.RemoveAll(from)
	}
	fmt.Fprintf(stdout, "daleq's folder is now %s: moved %d item(s), deleted %s of caches. The daemon starts there "+
		"with the next call\n", to, moved, disks.GB(uint64(dropped)))
	return 0, nil
}

// emptyFor reports whether a folder holds nothing of anyone's: the per-OS state directory, when daleq moves back
// there, may still hold what stays in it.
func emptyFor(dir string, entries []os.DirEntry) bool {
	for _, e := range entries {
		if dir != store.BaseRoot() || !stays[e.Name()] {
			return false
		}
	}
	return true
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// runningJobs counts the jobs whose supervisor is alive.
func runningJobs(paths store.Paths) int {
	locks, _ := filepath.Glob(filepath.Join(paths.Jobs(), "*", "supervisor.lock"))
	n := 0
	for _, l := range locks {
		if proc.LockHeld(l) {
			n++
		}
	}
	return n
}

// checkFolder makes sure daleq can work in dir: its locks and its socket.
func checkFolder(dir string) error {
	lock := filepath.Join(dir, ".daleq-check.lock")
	release, err := proc.HoldLock(lock)
	if err != nil {
		return fmt.Errorf("%s cannot hold daleq's locks: %w", dir, err)
	}
	release()
	os.Remove(lock)
	sock := filepath.Join(dir, "daleq.sock")
	if len(sock) > store.MaxSocketPath {
		return nil // the socket goes to a short directory elsewhere
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("%s cannot hold daleq's socket (%w): choose a folder on a disk with a native file system "+
			"(APFS, ext4, NTFS rather than exFAT or a network share)", dir, err)
	}
	l.Close()
	os.Remove(sock)
	return nil
}

// quiesce stops the daemon and holds its lock, so that none starts in the old folder while it moves. A service may
// start one again right away: it is stopped again.
func quiesce(paths store.Paths) (func(), error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := stopDaemon(paths, 10*time.Second); err != nil {
			return nil, err
		}
		release, err := proc.HoldLock(paths.DaemonLock())
		if err == nil {
			return release, nil
		}
		if !errors.Is(err, proc.ErrLocked) || time.Now().After(deadline) {
			return nil, fmt.Errorf("could not stop the daemon of %s: %w", paths.Root, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// transfer moves the entries of from into to, renaming where it can and copying across disks, and deletes the
// caches it leaves out. It returns how many entries moved and how many bytes of caches went.
func transfer(from, to string) (moved int, dropped int64, err error) {
	entries, err := os.ReadDir(from)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		src := filepath.Join(from, e.Name())
		if stays[e.Name()] {
			continue
		}
		if notMoved[e.Name()] || strings.HasPrefix(e.Name(), "daemon.log") {
			dropped += size(src)
			if err := os.RemoveAll(src); err != nil {
				return moved, dropped, err
			}
			continue
		}
		dst := filepath.Join(to, e.Name())
		if _, err := os.Lstat(dst); err == nil {
			_ = os.RemoveAll(src) // moved by an earlier, interrupted run
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			if err := copyTree(src, dst); err != nil {
				os.RemoveAll(dst)
				return moved, dropped, err
			}
			if err := os.RemoveAll(src); err != nil {
				return moved, dropped, err
			}
		}
		moved++
	}
	return moved, dropped, nil
}

// copyTree copies files and directories, keeping their permissions; links are copied as links.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		info, err := e.Info()
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case e.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case !e.Type().IsRegular():
			return nil // sockets and the like belong to a running process
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		return os.Chtimes(target, info.ModTime(), info.ModTime())
	})
}

func size(path string) int64 {
	var n int64
	_ = filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}
