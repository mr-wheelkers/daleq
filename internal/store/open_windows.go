//go:build windows

package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows file sharing. Plain os.Open leaves FILE_SHARE_DELETE out, and a file open without it can be neither
// deleted nor replaced by a rename. daleq's state is all "write a temp file, rename it over" (status.json,
// job.json, …) and log segments that rotate away, while other processes poll them every few tens of
// milliseconds: readers and writers failed each other all the time (a status read that failed made a running job
// look orphaned; a status write that failed lost a job's outcome). So readers here share delete, and the few
// moments where Windows still reports a file as busy (a rename landing, a virus scanner on a fresh file) are
// retried briefly.

const (
	errorSharingViolation = syscall.Errno(32)
	errorDeletePending    = syscall.Errno(303)
	busyRetryFor          = 2 * time.Second
)

// openShared opens path for reading, sharing read, write and delete.
func openShared(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// busy reports a transient Windows refusal: someone has the file open without sharing, or it is being replaced
// or deleted right now.
func busy(err error) bool {
	return errors.Is(err, errorSharingViolation) || errors.Is(err, errorDeletePending) ||
		errors.Is(err, syscall.ERROR_ACCESS_DENIED)
}

// retryBusy runs op until it succeeds, fails for another reason, or busyRetryFor has passed.
func retryBusy(op func() error) error {
	deadline := time.Now().Add(busyRetryFor)
	for delay := time.Millisecond; ; delay = min(delay*2, 50*time.Millisecond) {
		err := op()
		if err == nil || !busy(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
	}
}

// openRead opens a log file for reading. A file that is busy (a rotation is deleting it, or something holds it
// without sharing for a moment) reads as rotated away, which log readers retry from a fresh listing.
func openRead(path string) (*os.File, error) {
	f, err := openShared(path)
	if err != nil && busy(err) {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			pe.Err = fmt.Errorf("%w (%v)", fs.ErrNotExist, pe.Err)
		}
	}
	return f, err
}

// readFile is os.ReadFile for files that other processes replace by rename: it shares delete, so it never blocks
// a writer, and retries the moments where the file is busy.
//
// A file being replaced can also be missing by name for an instant on Windows, even with a POSIX-semantics rename
// (seen under load, for longer the heavier the load). "Missing" means something to callers (no status yet, so maybe
// no supervisor), so a not-found is believed only after a few quick retries, about 60 ms in all.
func readFile(path string) ([]byte, error) {
	var data []byte
	read := func() error {
		return retryBusy(func() error {
			f, err := openShared(path)
			if err != nil {
				return err
			}
			defer f.Close()
			data, err = io.ReadAll(f)
			return err
		})
	}
	err := read()
	for delay := time.Millisecond; err != nil && errors.Is(err, fs.ErrNotExist) && delay <= 32*time.Millisecond; delay *= 2 {
		time.Sleep(delay)
		err = read()
	}
	return data, err
}

// renameOver is os.Rename for replacing a file that others may be reading. A plain replace (MoveFileEx) fails while
// anyone has the target open, so under steady polling a writer would hardly ever get through. A POSIX-semantics
// rename (Windows 10 1709+, NTFS) swaps the name at once and leaves current readers with the old file, as rename(2)
// does; where it is not supported, MoveFileEx is used. Either is retried while the target is busy (a reader that
// does not share delete, such as another program).
func renameOver(from, to string) error {
	return retryBusy(func() error {
		err := posixRename(from, to)
		if errors.Is(err, errPosixRenameUnsupported) {
			return os.Rename(from, to)
		}
		return err
	})
}

var errPosixRenameUnsupported = errors.New("posix rename not supported")

func posixRename(from, to string) error {
	const (
		fileRenameInfoEx         = 22 // FILE_INFO_BY_HANDLE_CLASS FileRenameInfoEx
		renameReplaceIfExists    = 0x1
		renamePosixSemantics     = 0x2
		errorInvalidParameter    = syscall.Errno(87)
		errorNotSupported        = syscall.Errno(50)
		errorInvalidFunction     = syscall.Errno(1)
		fileNameOffset           = 20 // FILE_RENAME_INFO: Flags u32, pad u32, RootDirectory HANDLE, FileNameLength u32
		deleteAccess             = 0x00010000
		fileFlagBackupSemantics  = 0x02000000
		fileFlagOpenReparsePoint = 0x00200000
		shareAll                 = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	)
	src, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	dst, err := syscall.UTF16FromString(to)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	h, err := syscall.CreateFile(src, deleteAccess, shareAll, nil, syscall.OPEN_EXISTING,
		fileFlagBackupSemantics|fileFlagOpenReparsePoint, 0)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	defer syscall.CloseHandle(h)
	name := dst[:len(dst)-1] // without the NUL
	buf := make([]byte, fileNameOffset+2*len(name)+2)
	*(*uint32)(unsafe.Pointer(&buf[0])) = renameReplaceIfExists | renamePosixSemantics
	*(*uint32)(unsafe.Pointer(&buf[16])) = uint32(2 * len(name))
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&buf[fileNameOffset])), len(name)), name)
	err = windows.SetFileInformationByHandle(windows.Handle(h), fileRenameInfoEx, &buf[0], uint32(len(buf)))
	if err != nil {
		if errors.Is(err, errorInvalidParameter) || errors.Is(err, errorNotSupported) || errors.Is(err, errorInvalidFunction) {
			return errPosixRenameUnsupported
		}
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// removeSegment drops a rotated log segment. Windows keeps a deleted file's name, in "delete pending", until the
// last reader closes it, and opening it meanwhile fails. Renaming it first (allowed, readers share delete) frees
// the .seg name at once, so readers see it gone as on unix. It reports false when something was left behind (a
// .del file, or the segment itself), for a later rotation to sweep.
func removeSegment(path string) bool {
	del := path + ".del"
	if err := os.Rename(path, del); err != nil {
		return os.Remove(path) == nil
	}
	return os.Remove(del) == nil
}
