package server

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Read the kernel process table directly. Minimal distributions need no ps binary.
func terminalTaskList() ([]terminalTask, error) {
	dirs, e := os.ReadDir("/proc")
	if e != nil {
		return nil, e
	}
	var tasks []terminalTask
	for _, d := range dirs {
		pid, e := strconv.Atoi(d.Name())
		if e != nil || !d.IsDir() {
			continue
		}
		raw, e := os.ReadFile(filepath.Join("/proc", d.Name(), "stat"))
		if e != nil {
			continue
		}
		line := string(raw)
		begin, end := strings.IndexByte(line, '('), strings.LastIndexByte(line, ')')
		if begin < 0 || end <= begin {
			continue
		}
		fields := strings.Fields(line[end+1:])
		if len(fields) < 2 {
			continue
		}
		parent, e := strconv.Atoi(fields[1])
		if e != nil {
			continue
		}
		tasks = append(tasks, terminalTask{pid, parent, line[begin+1 : end]})
	}
	return tasks, nil
}
