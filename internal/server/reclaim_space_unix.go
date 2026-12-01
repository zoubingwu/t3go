//go:build darwin || linux

package server

import (
	"os"

	"golang.org/x/sys/unix"
)

func sqliteTempDirectory() string {
	for _, p := range []string{os.Getenv("SQLITE_TMPDIR"), os.Getenv("TMPDIR"), "/var/tmp", "/usr/tmp", "/tmp"} {
		if p != "" {
			if st, e := os.Stat(p); e == nil && st.IsDir() && unix.Access(p, unix.W_OK|unix.X_OK) == nil {
				return p
			}
		}
	}
	return "."
}
func volumeSpace(p string) (diskSpace, error) {
	var fs unix.Statfs_t
	var st unix.Stat_t
	if e := unix.Statfs(p, &fs); e != nil {
		return diskSpace{}, e
	}
	if e := unix.Stat(p, &st); e != nil {
		return diskSpace{}, e
	}
	return diskSpace{uint64(st.Dev), int64(fs.Bavail) * int64(fs.Bsize)}, nil
}
