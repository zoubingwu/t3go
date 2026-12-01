//go:build windows

package server

import (
	"context"
	"github.com/UserExistsError/conpty"
	"golang.org/x/sys/windows"
	"os"
	"unsafe"
)

func startNativeTerminal(shell string, args []string, cwd string, env []string, g terminalGrid) (*terminalProcess, error) {
	console, e := conpty.Start(windows.ComposeCommandLine(append([]string{shell}, args...)), conpty.ConPtyWorkDir(cwd), conpty.ConPtyEnv(env), conpty.ConPtyDimensions(g.cols, g.rows))
	if e != nil {
		return nil, e
	}
	process, e := os.FindProcess(console.Pid())
	if e != nil {
		console.Close()
		return nil, e
	}
	return &terminalProcess{ReadWriteCloser: console, shell: shell, pid: console.Pid(), resize: console.Resize,
		wait: func() (int, int) {
			defer process.Release()
			code, _ := console.Wait(context.Background())
			return int(code), 0
		},
		kill: func() { _ = process.Kill() },
	}, nil
}

func terminalTaskList() ([]terminalTask, error) {
	handle, e := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if e != nil {
		return nil, e
	}
	defer windows.CloseHandle(handle)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	var result []terminalTask
	for e = windows.Process32First(handle, &entry); e == nil; e = windows.Process32Next(handle, &entry) {
		result = append(result, terminalTask{int(entry.ProcessID), int(entry.ParentProcessID), windows.UTF16ToString(entry.ExeFile[:])})
	}
	if e != windows.ERROR_NO_MORE_FILES {
		return nil, e
	}
	return result, nil
}
