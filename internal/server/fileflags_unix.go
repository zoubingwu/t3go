//go:build !windows

package server

import (
	"os"
	"syscall"
)

const nonblockFlag = syscall.O_NONBLOCK
const nofollowFlag = syscall.O_NOFOLLOW

func fileInode(_ string, info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Ino), true
}

func assetFileIdentity(_ *os.File, info os.FileInfo) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}
