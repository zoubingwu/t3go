//go:build !windows

package server

import (
	"os"

	"golang.org/x/sys/unix"
)

// Adopt only descriptors supplied by the parent. Configure pipes before NewFile
// so cancellation and the one-second bootstrap deadline can interrupt a read.
func launcherFile(fd int, name string, ipc bool) *os.File {
	var st unix.Stat_t
	if fd < 0 || unix.Fstat(fd, &st) != nil {
		return nil
	}
	kind := st.Mode & unix.S_IFMT
	pipe := kind == unix.S_IFIFO || kind == unix.S_IFSOCK
	if ipc && !pipe {
		return nil
	}
	unix.CloseOnExec(fd)
	if pipe {
		_ = unix.SetNonblock(fd, true)
	}
	return os.NewFile(uintptr(fd), name)
}
