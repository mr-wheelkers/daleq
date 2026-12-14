// Package disks lists the disks of this machine and says how full they are, for choosing where daleq works.
package disks

import (
	"fmt"
	"sort"
)

// Disk is a mounted file system.
type Disk struct {
	Mount string `json:"mount"`
	Free  uint64 `json:"free_bytes"`
	Total uint64 `json:"total_bytes"`
	// Removable: an external or network disk, which may not always be there.
	Removable bool `json:"removable,omitempty"`
}

// List lists the disks a daleq folder could go on, the one with the most room first.
func List() []Disk {
	var out []Disk
	seen := map[string]bool{}
	for _, c := range candidates() {
		free, total, id, err := Space(c.Mount)
		if err != nil || total < 1e9 || seen[id] {
			continue
		}
		seen[id] = true
		c.Free, c.Total = free, total
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Free > out[j].Free })
	return out
}

// Free is the room left on the disk of path.
func Free(path string) (free, total uint64, err error) {
	free, total, _, err = Space(path)
	return free, total, err
}

// Low says how little room is left on the disk of path, when that is less than a tenth of it and less than
// 50 GB; "" when there is enough, or it cannot be told.
func Low(path string) string {
	free, total, err := Free(path)
	if err != nil {
		return ""
	}
	return low(free, total)
}

func low(free, total uint64) string {
	if total == 0 || free >= 50e9 || free >= total/10 {
		return ""
	}
	return fmt.Sprintf("%s free of %s", GB(free), GB(total))
}

// GB formats bytes for people.
func GB(n uint64) string {
	if n < 1e9 {
		return fmt.Sprintf("%.0f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}
