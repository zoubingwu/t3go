package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Match kernel socket inodes to the child processes of this server's terminals.
func procPreviewListeners(ctx context.Context, tasks map[int]terminalTask, owners map[int]terminalKey) []previewListener {
	ports := map[string]int{}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "0A" {
				continue
			}
			ip, hex, _ := strings.Cut(fields[1], ":")
			switch ip {
			case "00000000", "0100007F", "00000000000000000000000000000000", "00000000000000000000000001000000", "0000000000000000FFFF00000100007F":
			default:
				continue
			}
			port, err := strconv.ParseUint(hex, 16, 16)
			if err == nil {
				ports["socket:["+fields[9]+"]"] = int(port)
			}
		}
	}
	var out []previewListener
	budget := 50000
	for pid := range owners {
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if budget == 0 || ctx.Err() != nil {
				return nil
			}
			budget--
			target, err := os.Readlink(filepath.Join(dir, f.Name()))
			if port := ports[target]; err == nil && port != 0 {
				out = append(out, previewListener{pid, port, tasks[pid].name})
			}
		}
	}
	return out
}
