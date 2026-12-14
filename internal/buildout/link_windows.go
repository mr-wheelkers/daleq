//go:build windows

package buildout

import "io/fs"

// linkID: Windows tells the link count only of an open file, so linked artifacts count more than once there.
func linkID(fs.FileInfo) (string, bool) { return "", false }
