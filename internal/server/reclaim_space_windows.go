package server

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func sqliteTempDirectory() string { return os.TempDir() }
func volumeSpace(p string) (diskSpace, error) {
	abs, e := filepath.Abs(p)
	if e != nil {
		return diskSpace{}, e
	}
	ptr, e := windows.UTF16PtrFromString(abs)
	if e != nil {
		return diskSpace{}, e
	}
	var free uint64
	if e = windows.GetDiskFreeSpaceEx(ptr, &free, nil, nil); e != nil {
		return diskSpace{}, e
	}
	f, e := os.Open(abs)
	if e != nil {
		return diskSpace{}, e
	}
	defer f.Close()
	var st windows.ByHandleFileInformation
	if e = windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st); e != nil {
		return diskSpace{}, e
	}
	return diskSpace{uint64(st.VolumeSerialNumber), int64(free)}, nil
}
