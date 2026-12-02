package server

import (
	"os"
	"syscall"
)

func cliFileTimes(_ string, info os.FileInfo) (any, any) {
	st := info.Sys().(*syscall.Stat_t)
	return st.Dev, st.Birthtimespec.Nano() / 1e6
}
