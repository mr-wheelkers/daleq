// Package store keeps taskd's state on disk: one directory per job holding job.json (the daemon's record),
// status.json (the supervisor's record), output.log and, when cancelling, a cancel marker. Every JSON write is
// write-temp-then-rename, so a crash leaves the old or the new file, never half of one.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/mr-wheelkers/claude-the-dispatcher/internal/model"
)

// Paths of taskd's home.
type Paths struct{ Root string }

// DefaultRoot is $TASKD_HOME, else a per-OS state directory.
func DefaultRoot() string {
	if h := os.Getenv("TASKD_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "taskd")
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "taskd")
		}
		return filepath.Join(home, "AppData", "Local", "taskd")
	default:
		if d := os.Getenv("XDG_STATE_HOME"); d != "" {
			return filepath.Join(d, "taskd")
		}
		return filepath.Join(home, ".local", "state", "taskd")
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
func (p Paths) DaemonLock() string       { return filepath.Join(p.Root, "daemon.lock") }

// SupervisorLock is held by a job's supervisor for as long as it lives.
func (p Paths) SupervisorLock(id string) string {
	return filepath.Join(p.JobDir(id), "supervisor.lock")
}
func (p Paths) PIDFile() string { return filepath.Join(p.Root, "daemon.pid") }
func (p Paths) Config() string  { return filepath.Join(p.Root, "config.json") }

// Socket is $TASKD_SOCKET, else taskd.sock in the root (unix sockets work on Windows 10+ too).
func (p Paths) Socket() string {
	if s := os.Getenv("TASKD_SOCKET"); s != "" {
		return s
	}
	return filepath.Join(p.Root, "taskd.sock")
}

// Ensure creates the directories.
func (p Paths) Ensure() error { return os.MkdirAll(p.Jobs(), 0o755) }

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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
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
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// ReadJSON reads path into v.
func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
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

// LogSize is the size of a job's output so far.
func (p Paths) LogSize(id string) int64 {
	fi, err := os.Stat(p.Log(id))
	if err != nil {
		return 0
	}
	return fi.Size()
}

// ReadLog returns up to max bytes of output starting at offset, and the offset after them.
func (p Paths) ReadLog(id string, offset, max int64) ([]byte, int64, error) {
	f, err := os.Open(p.Log(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, offset, err
	}
	if offset < 0 {
		offset = 0
	}
	if offset > fi.Size() {
		offset = fi.Size()
	}
	n := fi.Size() - offset
	if max > 0 && n > max {
		n = max
	}
	buf := make([]byte, n)
	read, err := f.ReadAt(buf, offset)
	if err != nil && read < int(n) && !errors.Is(err, io.EOF) {
		return nil, offset, err
	}
	return buf[:read], offset + int64(read), nil
}

// TailLines returns the last n lines of a job's output (reading at most the last 256 KiB).
func (p Paths) TailLines(id string, n int) string {
	size := p.LogSize(id)
	start := size - 256*1024
	if start < 0 {
		start = 0
	}
	data, _, _ := p.ReadLog(id, start, 0)
	text := strings.TrimRight(string(data), "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if start > 0 && len(lines) > 1 {
		lines = lines[1:] // the first one is probably cut
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
