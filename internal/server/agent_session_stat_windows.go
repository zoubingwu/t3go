package server

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func cliFileTimes(path string, info os.FileInfo) (any, any) {
	st := info.Sys().(*syscall.Win32FileAttributeData)
	birth := st.CreationTime.Nanoseconds() / 1e6
	f, err := os.Open(path)
	if err != nil {
		return 0, birth
	}
	defer f.Close()
	var props windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &props) != nil {
		return 0, birth
	}
	return props.VolumeSerialNumber, birth
}
