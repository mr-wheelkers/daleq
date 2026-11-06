//go:build windows

package proc

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Every command started through NewGroup + Started runs in its own Job Object with KILL_ON_JOB_CLOSE:
//
//   - NewGroup adds CREATE_SUSPENDED (and CREATE_NEW_PROCESS_GROUP, for CTRL_BREAK).
//   - Started, right after cmd.Start, creates the job, assigns the still-suspended process to it, then resumes
//     its main thread. The command cannot run, and so cannot start children, before it is in the job: no race.
//   - Everything it starts inherits the job (nested jobs, Windows 8+), so Kill = TerminateJobObject takes the
//     whole tree, and GroupAlive = the job's count of active processes.
//   - If this process dies, its job handles close and Windows kills every tree it owned.
//
// The job handles live in this process, keyed by the root's pid; the pid is what callers already pass around.

var (
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procAttachConsole         = kernel32.NewProc("AttachConsole")
	procFreeConsole           = kernel32.NewProc("FreeConsole")
	procGetConsoleProcessList = kernel32.NewProc("GetConsoleProcessList")
	procIsProcessInJob        = kernel32.NewProc("IsProcessInJob")
	procSetConsoleCtrlHandler = kernel32.NewProc("SetConsoleCtrlHandler")
)

const stillActive = 259

// job is one command tree's Job Object.
type job struct {
	h      windows.Handle
	closed bool // the tree is gone and the handle released; the pid must not be acted on any more
}

var (
	jobsMu sync.Mutex
	jobs   = map[int]*job{}

	consoleMu sync.Mutex // AttachConsole/FreeConsole change process-wide state
)

// Shell returns the command that runs cmd through cmd.exe.
func Shell(cmd string) *exec.Cmd {
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: "/S /C \"" + cmd + "\""}
	return c
}

// ShellPipefail is Shell: cmd.exe has no pipefail, a pipeline's status is the last command's.
func ShellPipefail(cmd string) *exec.Cmd { return Shell(cmd) }

// PipefailShell is "": no shell here supports pipefail.
func PipefailShell() string { return "" }

// NewGroup prepares c to run in its own process group and Job Object. The process is created suspended; the
// caller must call Started right after c.Start, which puts it in the job and lets it run.
func NewGroup(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED
	// With a console of our own, the command shares it, so CTRL_BREAK can reach it directly. Without one (the
	// detached supervisor), it gets its own hidden console, which Terminate attaches to for the CTRL_BREAK.
	if !hasConsole() {
		c.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	}
}

// Started finishes what NewGroup began, once c.Start has succeeded: it creates a Job Object that kills its
// processes when closed, assigns the (still suspended) process to it and resumes it. On error the process has been
// terminated and c.Wait returns promptly.
func Started(c *exec.Cmd) error {
	pid := c.Process.Pid
	suspended := c.SysProcAttr != nil && c.SysProcAttr.CreationFlags&windows.CREATE_SUSPENDED != 0
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		_ = c.Process.Kill()
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	fail := func(err error) error {
		_ = windows.TerminateProcess(ph, 1)
		windows.CloseHandle(ph)
		return err
	}
	jh, err := newKillOnCloseJob()
	if err != nil {
		return fail(err)
	}
	if err := windows.AssignProcessToJobObject(jh, ph); err != nil {
		windows.CloseHandle(jh)
		return fail(fmt.Errorf("assign process %d to job object: %w", pid, err))
	}
	if suspended {
		if err := resumeProcess(pid); err != nil {
			_ = windows.TerminateJobObject(jh, 1)
			windows.CloseHandle(jh)
			return fail(fmt.Errorf("resume process %d: %w", pid, err))
		}
	}
	j := &job{h: jh}
	jobsMu.Lock()
	if old := jobs[pid]; old != nil && !old.closed { // the pid of an earlier, finished root was reused
		windows.CloseHandle(old.h)
		old.closed = true
	}
	jobs[pid] = j
	jobsMu.Unlock()
	go reap(j, ph)
	return nil
}

func newKillOnCloseJob() (windows.Handle, error) {
	jh, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create job object: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(jh, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(jh)
		return 0, fmt.Errorf("set job object limits: %w", err)
	}
	return jh, nil
}

// resumeProcess resumes the threads of a process created suspended (os/exec closes the thread handle it got
// from CreateProcess, so the thread is found again by its owner pid).
func resumeProcess(pid int) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	te := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := 0
	for err = windows.Thread32First(snap, &te); err == nil; err = windows.Thread32Next(snap, &te) {
		if te.OwnerProcessID != uint32(pid) {
			continue
		}
		th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
		if err != nil {
			return err
		}
		_, err = windows.ResumeThread(th)
		windows.CloseHandle(th)
		if err != nil {
			return err
		}
		resumed++
	}
	if resumed == 0 {
		return errors.New("no thread found")
	}
	return nil
}

// reap releases the job handle once the root has exited and nothing is left in the job. Leftovers keep it open
// until they are killed (or until this process exits, which kills them).
func reap(j *job, ph windows.Handle) {
	_, _ = windows.WaitForSingleObject(ph, windows.INFINITE)
	windows.CloseHandle(ph)
	for {
		jobsMu.Lock()
		if j.closed {
			jobsMu.Unlock()
			return
		}
		if n, err := activeProcesses(j.h); err == nil && n == 0 {
			windows.CloseHandle(j.h)
			j.closed = true
			jobsMu.Unlock()
			return
		}
		jobsMu.Unlock()
		time.Sleep(time.Second)
	}
}

// jobOf returns the job of the tree rooted at pid; known is false if pid was never started here.
func jobOf(pid int) (j *job, known bool) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	j, known = jobs[pid]
	return j, known
}

type basicAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

func activeProcesses(jh windows.Handle) (uint32, error) {
	var info basicAccounting
	err := windows.QueryInformationJobObject(jh, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return info.ActiveProcesses, err
}

// jobPids lists the processes in the job (at most 64, enough to find one to attach a console to).
func jobPids(jh windows.Handle) []int {
	var buf struct {
		Assigned, InList uint32
		Ids              [64]uintptr
	}
	err := windows.QueryInformationJobObject(jh, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&buf)), uint32(unsafe.Sizeof(buf)), nil)
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
		return nil
	}
	pids := make([]int, 0, buf.InList)
	for i := uint32(0); i < buf.InList && i < uint32(len(buf.Ids)); i++ {
		pids = append(pids, int(buf.Ids[i]))
	}
	return pids
}

// Detach starts c without a console and outside any job this process is in (when that job allows it), so it
// outlives the daemon or shell that started it. It is never put in one of our own jobs.
func Detach(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP
	if canBreakAway() {
		c.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
}

// canBreakAway reports whether this process is in a job whose children may be created outside it on request.
// (With SILENT_BREAKAWAY_OK they are outside anyway; without BREAKAWAY_OK, asking would make CreateProcess fail.)
func canBreakAway() bool {
	var in int32
	if r, _, _ := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&in))); r == 0 || in == 0 {
		return false
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return false
	}
	f := info.BasicLimitInformation.LimitFlags
	return f&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0 && f&windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK == 0
}

// hasConsole reports whether this process is attached to a console.
func hasConsole() bool {
	var pids [4]uint32
	r, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return r != 0
}

// Terminate asks the tree rooted at pid to stop: CTRL_BREAK_EVENT to its process group (console programs, Go
// programs and cmd.exe stop on it). The caller kills it after its grace period. When the event cannot be
// delivered at all, waiting would be pointless, so the job is terminated right away.
func Terminate(pid int) {
	if ctrlBreak(pid) {
		return
	}
	Kill(pid)
}

func ctrlBreak(pid int) bool {
	j, known := jobOf(pid)
	if !known {
		return false
	}
	jobsMu.Lock()
	if j.closed {
		jobsMu.Unlock()
		return false
	}
	members := append([]int{pid}, jobPids(j.h)...)
	jobsMu.Unlock()
	consoleMu.Lock()
	defer consoleMu.Unlock()
	if hasConsole() {
		// The command shares our console (see NewGroup), so only its own process group can be addressed. Parts of
		// the tree in other groups (`start /b` makes one) get no event; the caller's Kill takes them.
		return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid)) == nil
	}
	// The command has a console of its own, which only the tree uses (the job keeps it from handing it to
	// anything outside). Borrow it (attaching through the root, or any process of the tree if the root is gone)
	// and send the event to everything on it, whatever process group: that is the whole tree, and us, who
	// swallow it.
	for _, p := range members {
		if r, _, _ := procAttachConsole.Call(uintptr(p)); r == 0 {
			continue
		}
		// Installed after attaching: handlers registered while the process had no console are not called.
		procSetConsoleCtrlHandler.Call(swallowCtrl(), 1)
		err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, 0)
		time.Sleep(100 * time.Millisecond) // the event reaches us on a thread of its own; stay attached until then
		procFreeConsole.Call()
		return err == nil
	}
	return false
}

// swallowCtrl is a console control handler that takes CTRL_C and CTRL_BREAK before the Go runtime's handler can
// turn them into os.Interrupt (which the supervisor would read as a cancel, or which would end the process).
var swallowCtrl = sync.OnceValue(func() uintptr {
	return windows.NewCallback(func(event uint32) uintptr {
		if event == windows.CTRL_C_EVENT || event == windows.CTRL_BREAK_EVENT {
			return 1
		}
		return 0
	})
})

// Kill terminates every process of the tree rooted at pid (TerminateJobObject) and waits briefly for them to go.
func Kill(pid int) {
	j, known := jobOf(pid)
	if !known {
		killOne(pid)
		return
	}
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if j.closed {
		return
	}
	_ = windows.TerminateJobObject(j.h, 1)
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if n, err := activeProcesses(j.h); err != nil || n == 0 {
			return
		}
	}
}

// killOne terminates a single process that was not started here (so has no job of ours).
func killOne(pid int) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	_ = windows.TerminateProcess(h, 1)
}

// GroupAlive reports whether any process of the tree rooted at pid is still running.
func GroupAlive(pid int) bool {
	j, known := jobOf(pid)
	if !known {
		return Alive(pid)
	}
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if j.closed {
		return false
	}
	n, err := activeProcesses(j.h)
	return err != nil || n > 0
}

// Alive reports whether process pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// Signal is a no-op on Windows: the supervisor polls its cancel file, and killing it would orphan the command.
func Signal(pid int) {}

// StartTime is not implemented on Windows; callers then never kill by a recorded pid.
func StartTime(pid int) (time.Time, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}, false
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, created.Nanoseconds()), true
}
