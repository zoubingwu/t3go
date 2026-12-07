package server

import (
	"golang.org/x/sys/windows"
	"os"
)

const nonblockFlag = 0
const nofollowFlag = 0

func fileInode(path string, info os.FileInfo) (uint64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, info) {
		return 0, false
	}
	_, inode, ok := assetFileIdentity(f, st)
	return inode, ok
}

func assetFileIdentity(f *os.File, _ os.FileInfo) (uint64, uint64, bool) {
	var props windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &props) != nil {
		return 0, 0, false
	}
	return uint64(props.VolumeSerialNumber), uint64(props.FileIndexHigh)<<32 | uint64(props.FileIndexLow), true
}
