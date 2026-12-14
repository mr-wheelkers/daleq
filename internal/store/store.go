// Package store keeps daleq's state on disk: one directory per job holding job.json (the daemon's record),
// status.json (the supervisor's record), output.log and, when cancelling, a cancel marker. Every JSON write is
// write-temp-then-rename, so a crash leaves the old or the new file, never half of one.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// Paths of daleq's home.
type Paths struct{ Root string }

// DefaultRoot is $DALEQ_HOME, else the folder chosen with `daleq home` (ChosenRoot), else a per-OS state
// directory (BaseRoot).
func DefaultRoot() string {
	root, _ := RootSource()
	return root
}

// Where the home comes from, as RootSource says.
const (
	FromEnv     = "DALEQ_HOME"
	FromChoice  = "chosen with daleq home"
	FromDefault = "the default"
)

// RootSource is DefaultRoot and where it comes from.
func RootSource() (root, source string) {
	if h := os.Getenv("DALEQ_HOME"); h != "" {
		return h, FromEnv
	}
	base := BaseRoot()
	if chosen := ChosenRoot(base); chosen != "" {
		return chosen, FromChoice
	}
	return base, FromDefault
}

// PointerFile is where the folder chosen with `daleq home` is written down: in the per-OS state directory, where
// every daleq process looks first.
func PointerFile(base string) string { return filepath.Join(base, "home.path") }

// ChosenRoot is the folder written in base's pointer file, or "" when there is none.
func ChosenRoot(base string) string {
	data, err := os.ReadFile(PointerFile(base))
	if err != nil {
		return ""
	}
	if p := strings.TrimSpace(string(data)); filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return ""
}

// Missing explains a chosen home that is not there, its disk not connected, say: daleq must not start an empty
// one in its place, on whatever disk holds the mount point. "" when the home is there or was not chosen.
func Missing(root, source string) string {
	if source != FromChoice {
		return ""
	}
	if fi, err := os.Stat(root); err == nil && fi.IsDir() {
		return ""
	}
	return fmt.Sprintf("daleq's folder %s is not there: is its disk connected? (`daleq home` shows it, "+
		"`daleq home PATH` moves it, deleting %s puts it back in the default place)", root, PointerFile(BaseRoot()))
}

// BaseRoot is the per-OS state directory: the home unless DALEQ_HOME or `daleq home` say otherwise.
func BaseRoot() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "daleq")
	case "windows":
		return windowsDefaultRoot() // %USERPROFILE%\.daleq, out of AppData: see home.go
	default:
		if d := os.Getenv("XDG_STATE_HOME"); d != "" {
			return filepath.Join(d, "daleq")
		}
		return filepath.Join(home, ".local", "state", "daleq")
	}
}

func (p Paths) Jobs() string             { return filepath.Join(p.Root, "jobs") }
func (p Paths) JobDir(id string) string  { return filepath.Join(p.Jobs(), id) }
func (p Paths) JobFile(id string) string { return filepath.Join(p.JobDir(id), "job.json") }
func (p Paths) Status(id string) string  { return filepath.Join(p.JobDir(id), "status.json") }
func (p Paths) Log(id string) string     { return filepath.Join(p.JobDir(id), "output.log") }
func (p Paths) Cancel(id string) string  { return filepath.Join(p.JobDir(id), "cancel") }
func (p Paths) Spec(id string) string    { return filepath.Join(p.JobDir(id), "spec.json") }
func (p Paths) Result(id string) string  { return filepath.Join(p.JobDir(id), "result.json") }
func (p Paths) DaemonLog() string        { return filepath.Join(p.Root, "daemon.log") }
func (p Paths) Pools() string            { return filepath.Join(p.Root, "pools.json") }

// Held is what a node with a home of its own last held for its coordinator.
func (p Paths) Held() string { return filepath.Join(p.Root, "held.json") }

// HealLog is where the last heal of a pool slot logged to.
func (p Paths) HealLog(pool, slot string) string {
	safe := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r < ' ' {
			return '_'
		}
		return r
	}, slot)
	return filepath.Join(p.Root, "pools", pool+"."+safe+".heal.log")
}
func (p Paths) DaemonLock() string { return filepath.Join(p.Root, "daemon.lock") }

// SupervisorLock is held by a job's supervisor for as long as it lives.
func (p Paths) SupervisorLock(id string) string {
	return filepath.Join(p.JobDir(id), "supervisor.lock")
}
func (p Paths) PIDFile() string { return filepath.Join(p.Root, "daemon.pid") }
func (p Paths) Config() string  { return filepath.Join(p.Root, "config.json") }

// HomeID names this daleq home: a random id created on first use. Two processes with the same HomeID share one
// home (the coordinator and a node on the same machine), so nothing needs copying between them.
func (p Paths) HomeID() string {
	f := filepath.Join(p.Root, "home.id")
	for attempt := 0; attempt < 3; attempt++ {
		if b, err := os.ReadFile(f); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return strings.TrimSpace(string(b))
		}
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		id := hex.EncodeToString(b)
		_ = os.MkdirAll(p.Root, 0o700)
		// O_EXCL: of two processes creating it at once, exactly one wins and the other reads the winner's id.
		fh, err := os.OpenFile(f, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			continue
		}
		_, werr := fh.WriteString(id + "\n")
		fh.Close()
		if werr == nil {
			return id
		}
		os.Remove(f)
	}
	return "unknown"
}

// Ensure creates the directories. Job output and environments are private to the user: a jobs directory made
// by an older daleq (world-readable) is tightened too.
func (p Paths) Ensure() error {
	if err := os.MkdirAll(p.Jobs(), 0o700); err != nil {
		return err
	}
	return os.Chmod(p.Jobs(), 0o700)
}

// SecureHome closes the home to other users where its mode bits cannot: on Windows it gets an owner-only DACL
// (this user and SYSTEM), since a home under a shared parent would otherwise let others read job environments and
// use the socket. A home that is a junction or symlink, or is owned by someone else, is reported and left alone.
// On unix it does nothing: daleq creates its files 0600 and its directories 0700.
// Best effort: the daemon warns and carries on when this fails.
func (p Paths) SecureHome() error {
	if err := secureHome(p.Root); err != nil {
		return fmt.Errorf("daleq home %s: %w", p.Root, err)
	}
	return nil
}

// WriteJSON writes v to path atomically.
func WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(data, '\n'))
}

// WriteFileAtomic writes data to a temp file next to path and renames it into place.
func WriteFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := renameOver(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// ReadJSON reads path into v.
func ReadJSON(path string, v any) error {
	data, err := readFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// SaveJob writes a job's record.
func (p Paths) SaveJob(j *model.Job) error { return WriteJSON(p.JobFile(j.ID), j) }

// ReadStatus reads the supervisor's record; ok is false when there is none yet.
func (p Paths) ReadStatus(id string) (st model.Status, ok bool, err error) {
	err = ReadJSON(p.Status(id), &st)
	if errors.Is(err, fs.ErrNotExist) {
		return st, false, nil
	}
	return st, err == nil, err
}

// LoadAll reads every job, oldest first. Unreadable records are renamed *.corrupt and reported, not dropped
// silently.
func (p Paths) LoadAll() ([]*model.Job, []string) {
	entries, _ := os.ReadDir(p.Jobs())
	var jobs []*model.Job
	var problems []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		var j model.Job
		path := p.JobFile(e.Name())
		if err := ReadJSON(path, &j); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // a job directory whose record was never written (crash during submit)
			}
			problems = append(problems, fmt.Sprintf("%s: %v", path, err))
			os.Rename(path, path+".corrupt")
			continue
		}
		jobs = append(jobs, &j)
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].Seq < jobs[b].Seq })
	return jobs, problems
}
