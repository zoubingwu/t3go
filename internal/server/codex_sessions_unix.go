//go:build !windows

package server

import "os"

func linkCodexSessionsDirectory(target, link string) error {
	return os.Symlink(target, link)
}
