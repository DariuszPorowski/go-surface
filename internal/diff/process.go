package diff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// After the worker exits, owned descendants get drainGrace to finish on their
// own and are then terminated; owned processes still alive at drainDeadline
// leave the drain unproven. Snapshot deletion waits for a proven drain.
const (
	drainGrace    = 1 * time.Second
	drainDeadline = 5 * time.Second
	drainPoll     = 25 * time.Millisecond
)

// errUndrained marks a worker whose owned processes were not proven to exit.
var errUndrained = errors.New("owned analysis processes did not exit")

// Package-private seams for deterministic lifecycle tests.
var (
	ownership  = processOwnership
	drainNow   = time.Now
	drainSleep = time.Sleep
)

// drainOwned waits until no owned process remains, terminating stragglers
// after drainGrace. A liveness error, or owned processes still alive at
// drainDeadline, leaves the drain unproven. The ownership queries read
// process tables or a job object and do not block.
func drainOwned(live func() (bool, error), terminate func() error) error {
	start := drainNow()
	terminated := false
	var terminateErr error
	for {
		alive, err := live()
		if err != nil {
			return fmt.Errorf("%w: cannot verify owned processes: %w", errUndrained, err)
		}
		if !alive {
			return nil
		}
		elapsed := drainNow().Sub(start)
		if elapsed >= drainDeadline {
			return errors.Join(fmt.Errorf("%w within %s", errUndrained, drainDeadline), terminateErr)
		}
		if !terminated && elapsed >= drainGrace {
			terminated = true
			terminateErr = terminate()
		}
		drainSleep(min(drainPoll, drainDeadline-elapsed))
	}
}

// sessionLive reports whether a process in pids still belongs to the owned
// session. A process that exits during the scan (ESRCH) is ignored; any other
// failure to read a session leaves membership unproven unless a live member
// is found anyway. Neither Linux nor Darwin reports EPERM for getsid, so no
// other error proves that a process is outside the session.
func sessionLive(pids []int, owner int, getsid func(int) (int, error), zombie func(int) bool) (bool, error) {
	var unverified error
	for _, pid := range pids {
		session, err := getsid(pid)
		switch {
		case errors.Is(err, syscall.ESRCH):
		case err != nil:
			if unverified == nil {
				unverified = fmt.Errorf("session of process %d: %w", pid, err)
			}
		case session == owner && !zombie(pid):
			return true, nil
		}
	}
	return false, unverified
}

// incompleteWorkerExit reports whether err consists only of the analysis
// worker's documented exit status for a report it could not complete.
func incompleteWorkerExit(err error) bool {
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	for _, e := range errs {
		if exit, ok := e.(*exec.ExitError); !ok || exit.ExitCode() != 2 {
			return false
		}
	}
	return len(errs) > 0
}

// runOwnedWorker sends input only after ownership is established. The trusted
// worker must read its request before launching any analysis subprocess.
func runOwnedWorker(ctx context.Context, executable string, args, environment []string, request []byte) ([]byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	command := exec.Command(executable, args...)
	command.Env = environment
	command.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	attach, terminate, force, live, release, err := ownership(command)
	if err != nil {
		return nil, nil, err
	}
	input, err := command.StdinPipe()
	if err != nil {
		return nil, nil, errors.Join(err, release())
	}
	if err := command.Start(); err != nil {
		return nil, nil, errors.Join(err, input.Close(), release())
	}
	if err := attach(); err != nil {
		return nil, nil, errors.Join(err, command.Process.Kill(), command.Wait(), input.Close(), release())
	}
	done := make(chan struct{})
	var cancellation sync.WaitGroup
	var cancelErr error
	cancellation.Go(func() {
		select {
		case <-ctx.Done():
			cancelErr = terminate()
			// x/tools owns separate Go-driver groups: allow its 5s escalation
			// and 30s pipe drain before forcing the worker itself.
			timer := time.NewTimer(40 * time.Second)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				cancelErr = errors.Join(cancelErr, force())
			}
		case <-done:
		}
	})
	_, writeErr := io.Copy(input, bytes.NewReader(request))
	closeErr := input.Close()
	waitErr := command.Wait()
	close(done)
	cancellation.Wait()
	// Neither the worker's exit nor releasing ownership proves that every
	// descendant has exited; verify it before anyone deletes the snapshot.
	drainErr := drainOwned(live, force)
	releaseErr := release()
	if ctx.Err() != nil {
		return stdout.Bytes(), stderr.Bytes(), errors.Join(ctx.Err(), cancelErr, drainErr, releaseErr)
	}
	return stdout.Bytes(), stderr.Bytes(), errors.Join(writeErr, closeErr, waitErr, drainErr, releaseErr)
}
