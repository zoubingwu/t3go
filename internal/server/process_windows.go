package server

import (
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"time"
)

func processSignal(*os.ProcessState) string { return "" }

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(handle)
	var code uint32
	return windows.GetExitCodeProcess(handle, &code) == nil && code == 259
}

func isolateWorktreeProcess(cmd *exec.Cmd) { cmd.WaitDelay = 2 * time.Second }

func prepareCloneProcess(cmd *exec.Cmd) func() {
	isolateWorktreeProcess(cmd)
	return func() {}
}
