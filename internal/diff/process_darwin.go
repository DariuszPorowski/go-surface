package diff

import "golang.org/x/sys/unix"

// zombie reports SZOMB from <sys/proc.h>.
func zombie(pid int) bool {
	process, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && process.Proc.P_stat == 5
}

func processIDs() ([]int, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(processes))
	for _, process := range processes {
		if process.Proc.P_pid > 0 {
			pids = append(pids, int(process.Proc.P_pid))
		}
	}
	return pids, nil
}
