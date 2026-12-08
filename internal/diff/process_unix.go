//go:build linux || darwin

package diff

import (
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func processOwnership(command *exec.Cmd) (attach, terminate, force func() error, live func() (bool, error), release func() error, err error) {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	signalGroup := func(signal syscall.Signal) func() error {
		return func() error {
			err := syscall.Kill(-command.Process.Pid, signal)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}
	}
	force = func() error {
		owner := command.Process.Pid
		// Go drivers create their own groups, but remain in the owned session.
		// Keep the session leader until its other groups have been terminated.
		stopErr := signalGroup(syscall.SIGSTOP)()
		pids, err := processIDs()
		failures := []error{stopErr}
		if err != nil {
			failures = append(failures, err)
		}
		for _, pid := range pids {
			session, err := unix.Getsid(pid)
			if errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if session != owner {
				continue
			}
			group, err := unix.Getpgid(pid)
			if errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if group == owner {
				continue
			}
			// Recheck membership after looking up the group, before signaling it.
			session, err = unix.Getsid(pid)
			if errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if session == owner {
				if err := unix.Kill(-group, unix.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					failures = append(failures, err)
				}
			}
		}
		return errors.Join(errors.Join(failures...), signalGroup(syscall.SIGKILL)())
	}
	attach = func() error {
		_, err := processIDs()
		return err
	}
	// Every owned descendant stays in the worker's session after it exits.
	// Zombies hold no files or directories and may never be reaped where no
	// init process collects them, so they do not count as live.
	live = func() (bool, error) {
		pids, err := processIDs()
		if err != nil {
			return false, err
		}
		return sessionLive(pids, command.Process.Pid, unix.Getsid, zombie)
	}
	return attach, signalGroup(syscall.SIGINT), force, live, func() error { return nil }, nil
}

// transientRemoval is Windows-specific; POSIX deletion has no sharing locks.
func transientRemoval(error) bool { return false }

func canonicalPath(path string) (string, error) { return filepath.EvalSymlinks(path) }
