//go:build !windows

package server

import (
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func startNativeTerminal(shell string, args []string, cwd string, env []string, g terminalGrid) (*terminalProcess, error) {
	cmd := exec.Command(shell, args...)
	cmd.Dir = cwd
	cmd.Env = env
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(g.cols), Rows: uint16(g.rows)})
	if err != nil {
		return nil, err
	}
	// Register the master with Go's poller so Close interrupts a pending read or write.
	fd, e := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	master.Close()
	if e == nil {
		e = unix.SetNonblock(fd, true)
	}
	if e != nil {
		if fd >= 0 {
			unix.Close(fd)
		}
		cmd.Process.Kill()
		cmd.Wait()
		return nil, e
	}
	file := os.NewFile(uintptr(fd), "terminal")
	raw, _ := file.SyscallConn()
	exited := make(chan struct{})
	return &terminalProcess{ReadWriteCloser: file, shell: shell, pid: cmd.Process.Pid,
		resize: func(cols, rows int) error {
			var err error
			e := raw.Control(func(fd uintptr) {
				err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
			})
			if e != nil {
				return e
			}
			return err
		},
		wait: func() (int, int) {
			cmd.Wait()
			close(exited)
			st := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if st.Signaled() {
				return 0, int(st.Signal())
			}
			return st.ExitStatus(), 0
		},
		kill: func() {
			_ = cmd.Process.Signal(syscall.SIGHUP)
			if e := cmd.Process.Signal(syscall.SIGTERM); e != nil {
				return
			}
			go func() {
				select {
				case <-exited:
				case <-time.After(time.Second):
					_ = cmd.Process.Kill()
				}
			}()
		},
	}, nil
}
