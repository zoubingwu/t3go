package server

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func cliFileTimes(path string, info os.FileInfo) (any, any) {
	dev := info.Sys().(*syscall.Stat_t).Dev
	var st unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &st) == nil && st.Mask&unix.STATX_BTIME != 0 {
		return dev, st.Btime.Sec*1000 + int64(st.Btime.Nsec)/1e6
	}
	return dev, nil
}
