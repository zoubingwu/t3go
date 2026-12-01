//go:build !windows && !linux

package server

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func terminalTaskList() ([]terminalTask, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	executable := "/bin/ps"
	if _, e := os.Stat(executable); e != nil {
		executable = "/usr/bin/ps"
	}
	cmd := exec.CommandContext(ctx, executable, "-eo", "pid=,ppid=,comm=")
	var result cappedOutput
	result.limit = 512 << 10
	cmd.Stdout = &result
	if e := cmd.Run(); e != nil {
		return nil, e
	}
	if result.truncated {
		return nil, io.ErrShortBuffer
	}
	var tasks []terminalTask
	for line := range strings.SplitSeq(result.b.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, e := strconv.Atoi(fields[0])
		if e != nil {
			continue
		}
		parent, e := strconv.Atoi(fields[1])
		if e != nil {
			continue
		}
		tasks = append(tasks, terminalTask{pid, parent, strings.Join(fields[2:], " ")})
	}
	return tasks, nil
}
