package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Servers predating the SQLite owner lock left a PID in their runtime file.
// A newer process with the same PID can only be ruled out by its start time.
func legacyServerOwns(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, "server-runtime.json"))
	if err != nil {
		return false
	}
	var record struct {
		pairState
		OwnerID *string
	}
	if json.Unmarshal(raw, &record) != nil || record.OwnerID != nil || record.Version != 1 || record.Origin == "" || record.Port < 1 || record.Port > 65535 || !processAlive(record.PID) {
		return false
	}
	recorded, err := time.Parse(time.RFC3339Nano, record.StartedAt)
	if err != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	layout := "Mon Jan _2 15:04:05 2006"
	if runtime.GOOS == "windows" {
		powershell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		cmd = exec.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-Command", fmt.Sprintf("(Get-Process -Id %d -ErrorAction Stop).StartTime.ToUniversalTime().ToString('o')", record.PID))
		layout = time.RFC3339Nano
	} else {
		cmd = exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(record.PID), "-o", "lstart=")
	}
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	raw, err = cmd.Output()
	if err != nil {
		return true
	}
	started, err := time.Parse(layout, strings.TrimSpace(string(raw)))
	return err != nil || !started.After(recorded.Add(time.Second))
}
