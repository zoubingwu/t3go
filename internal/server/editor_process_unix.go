//go:build !windows

package server

import (
	"os/exec"
	"syscall"
)

func prepareEditorProcess(cmd *exec.Cmd, id string, wait bool) error {
	if !wait {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	return nil
}
