package diff

import (
	"bytes"
	"os"
	"strconv"
)

func zombie(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The command name may contain spaces or parentheses; the state follows
	// the last closing parenthesis.
	end := bytes.LastIndexByte(data, ')')
	return end >= 0 && len(data) > end+2 && data[end+2] == 'Z'
}

func processIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 && entry.IsDir() {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
