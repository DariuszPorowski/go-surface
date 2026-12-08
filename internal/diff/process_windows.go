package diff

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobProcessIDs mirrors JOBOBJECT_BASIC_PROCESS_ID_LIST with a fixed list.
type jobProcessIDs struct {
	Assigned uint32
	Listed   uint32
	IDs      [16]uintptr
}

func processOwnership(command *exec.Cmd) (attach, terminate, force func() error, live func() (bool, error), release func() error, err error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return nil, nil, nil, nil, nil, errors.Join(err, windows.CloseHandle(job))
	}
	var once sync.Once
	var closeErr error
	closeJob := func() error {
		once.Do(func() { closeErr = windows.CloseHandle(job) })
		return closeErr
	}
	attach = func() error {
		process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(command.Process.Pid))
		if err != nil {
			return err
		}
		return errors.Join(windows.AssignProcessToJobObject(job, process), windows.CloseHandle(process))
	}
	// Terminating keeps the job open so the drain can still count members;
	// closing it (kill-on-close) is the final release.
	kill := func() error { return windows.TerminateJobObject(job, 1) }
	live = func() (bool, error) {
		var list jobProcessIDs
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&list)), uint32(unsafe.Sizeof(list)), nil)
		if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
			return false, err
		}
		return list.Assigned > 0, nil
	}
	return attach, kill, kill, live, closeJob, nil
}

// transientRemoval reports deletion failures that another process's short
// open handle (indexers, scanners, watchers) or a pending delete produces.
func transientRemoval(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}

// canonicalPath resolves symlinks, NTFS junctions, mount points and short
// names; filepath.EvalSymlinks alone leaves NTFS junctions unresolved.
func canonicalPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	handle := windows.Handle(file.Fd())
	length, err := windows.GetFinalPathNameByHandle(handle, nil, 0, 0)
	if err != nil {
		_ = file.Close()
		return filepath.EvalSymlinks(path)
	}
	buffer := make([]uint16, length)
	_, err = windows.GetFinalPathNameByHandle(handle, &buffer[0], length, 0)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		return "", errors.Join(err, closeErr)
	}
	resolved := windows.UTF16ToString(buffer)
	if unc, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
		return `\\` + unc, nil
	}
	return strings.TrimPrefix(resolved, `\\?\`), nil
}
