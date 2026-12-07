package server

import (
	"context"
	"runtime"

	"golang.org/x/sys/windows"
)

var executionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")

func inhibitWindowsSleep(ctx context.Context) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const continuous = 0x80000000
	const systemRequired = 0x00000001
	_, _, _ = executionState.Call(continuous | systemRequired)
	defer executionState.Call(continuous)
	<-ctx.Done()
}
