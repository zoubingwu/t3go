//go:build !windows

package server

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

func listenChatBroker() (net.Listener, string, func(), error) {
	for _, parent := range []string{"/tmp", os.TempDir()} {
		base, err := filepath.EvalSymlinks(parent)
		if err != nil {
			continue
		}
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		private := int(st.Uid) == os.Getuid() && info.Mode().Perm()&0022 == 0
		system := st.Uid == 0 && (info.Mode().Perm()&0022 == 0 || info.Mode()&os.ModeSticky != 0)
		if !private && !system {
			continue
		}
		dir, err := os.MkdirTemp(base, "t3-token-")
		if err != nil {
			continue
		}
		endpoint := filepath.Join(dir, "s")
		l, err := net.Listen("unix", endpoint)
		if err != nil {
			_ = os.Remove(dir)
			continue
		}
		return l, endpoint, func() { _ = l.Close(); _ = os.Remove(dir) }, nil
	}
	return nil, "", nil, errors.New("Could not start the private managed token listener.")
}
func dialChatBroker(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}
