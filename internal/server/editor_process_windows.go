package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func prepareEditorProcess(cmd *exec.Cmd, id string, wait bool) error {
	attr := &syscall.SysProcAttr{HideWindow: true}
	cmd.SysProcAttr = attr
	if !wait {
		attr.CreationFlags = windows.CREATE_NEW_PROCESS_GROUP
	}
	if id == "file-manager" && len(cmd.Args) == 3 && cmd.Args[1] == "/select," {
		path := cmd.Args[2]
		if strings.ContainsRune(path, '"') {
			return editorError("UnsupportedTarget", id, nil)
		}
		attr.CmdLine = syscall.EscapeArg(cmd.Path) + ` /select,"` + path + `"`
		return nil
	}
	switch strings.ToLower(filepath.Ext(cmd.Path)) {
	case ".bat", ".cmd":
		args := append([]string{cmd.Path}, cmd.Args[1:]...)
		for i, v := range args {
			// Batch launchers expand the command a second time when forwarding %*.
			if strings.ContainsAny(v, "\"%!") || strings.ContainsFunc(v, func(r rune) bool { return r < 32 || r == 127 }) {
				return editorError("UnsupportedTarget", id, nil)
			}
			args[i] = `"` + v + `"`
		}
		root := os.Getenv("SystemRoot")
		if !filepath.IsAbs(root) {
			return editorError("CommandNotFound", id, object{"command": "cmd.exe"})
		}
		cmd.Path = filepath.Join(root, "System32", "cmd.exe")
		attr.CmdLine = syscall.EscapeArg(cmd.Path) + ` /d /v:off /s /c "` + strings.Join(args, " ") + `"`
	}
	return nil
}
