//go:build !windows

package disks

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// Space is the room on the disk of path, and an id that is the same for every path on that disk.
func Space(path string) (free, total uint64, id string, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, "", err
	}
	var s unix.Stat_t
	if err := unix.Stat(path, &s); err != nil {
		return 0, 0, "", err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(st.Blocks) * uint64(st.Bsize), fmt.Sprint(s.Dev), nil
}

func candidates() []Disk {
	home, _ := os.UserHomeDir()
	out := []Disk{{Mount: home}}
	switch runtime.GOOS {
	case "darwin":
		vols, _ := filepath.Glob("/Volumes/*")
		for _, v := range vols {
			if fi, err := os.Stat(v); err == nil && fi.IsDir() && filepath.Base(v) != "Recovery" {
				out = append(out, Disk{Mount: v, Removable: true})
			}
		}
	default:
		f, err := os.Open("/proc/self/mounts")
		if err != nil {
			return out
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 3 || !strings.HasPrefix(fields[0], "/dev/") {
				continue // tmpfs, proc, WSL's drvfs and 9p (Windows drives: slow, and no unix sockets) and the like
			}
			mount := strings.ReplaceAll(fields[1], `\040`, " ")
			if mount == "/" || strings.HasPrefix(mount, "/boot") || strings.HasPrefix(mount, "/snap") {
				continue
			}
			out = append(out, Disk{Mount: mount, Removable: strings.HasPrefix(mount, "/media") ||
				strings.HasPrefix(mount, "/run/media") || strings.HasPrefix(mount, "/mnt")})
		}
	}
	return out
}
