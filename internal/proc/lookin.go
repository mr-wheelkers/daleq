package proc

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// LookIn finds an executable named name in the directories of path (a PATH value), as a shell with that PATH
// would. On Windows it tries PATHEXT's extensions. "" when there is none.
func LookIn(path, name string) string {
	exts := []string{""}
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		exts = nil
		pe := os.Getenv("PATHEXT")
		if pe == "" {
			pe = ".COM;.EXE;.BAT;.CMD"
		}
		for _, e := range strings.Split(pe, ";") {
			if e != "" {
				exts = append(exts, strings.ToLower(e))
			}
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			p := filepath.Join(dir, name+ext)
			fi, err := os.Stat(p)
			if err != nil || fi.IsDir() {
				continue
			}
			if runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 {
				continue
			}
			return p
		}
	}
	return ""
}
