//go:build !windows

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type bootServiceState struct {
	Protocol      int             `json:"protocol"`
	ActiveVersion string          `json:"activeVersion"`
	Update        json.RawMessage `json:"update,omitempty"`
}

func readBootState(base string) (bootServiceState, error) {
	var state bootServiceState
	b, err := os.ReadFile(filepath.Join(base, "runtime", "service-state.json"))
	if err != nil {
		return state, err
	}
	if json.Unmarshal(b, &state) != nil || !validServiceVersion(state.ActiveVersion) {
		return state, errors.New("Service state is invalid or unsupported.")
	}
	return state, nil
}

func (s bootServiceState) pending() bool {
	var update struct{ Status string }
	return json.Unmarshal(s.Update, &update) == nil && update.Status == "pending"
}

func ServiceLauncher(ctx context.Context, args []string) error {
	base := os.Getenv("T3CODE_HOME")
	if len(args) == 2 && args[0] == "--base-dir" {
		base = args[1]
	} else if len(args) != 0 {
		return fmt.Errorf("unexpected service launcher arguments")
	}
	if strings.TrimSpace(base) == "" {
		return errors.New("T3CODE_HOME is required by the T3 Code service launcher.")
	}
	base = absDir(base)
	state, err := readBootState(base)
	if err != nil {
		return err
	}
	if state.Protocol != 3 && state.Protocol != 4 || state.pending() {
		return errors.New("Service state is invalid or unsupported.")
	}
	_, config, err := readServiceEnvironment(base)
	if err != nil {
		return err
	}
	versionDir := filepath.Join(base, "runtime", "versions", state.ActiveVersion)
	entry := filepath.Join(versionDir, "t3go")
	if _, err := os.Stat(entry); os.IsNotExist(err) {
		entry = filepath.Join(versionDir, "t3")
	}
	if _, err := os.Stat(entry); err != nil || serviceFileText(filepath.Join(versionDir, ".install-complete")) != state.ActiveVersion {
		return fmt.Errorf("Selected t3@%s runtime is missing or incomplete.", state.ActiveVersion)
	}
	for ctx.Err() == nil {
		err := withMaintenanceDB(ctx, filepath.Join(base, "runtime", "service-serving.lock"), "rwc", func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
				return err
			}
			return launchServiceProcess(ctx, base, entry, state, config)
		})
		if ctx.Err() != nil {
			return nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 78 {
			return err
		}
		if !waitStorage(ctx, 30*time.Second) {
			return nil
		}
	}
	return nil
}

func launchServiceProcess(ctx context.Context, base, entry string, state bootServiceState, config map[string]string) error {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
	}
	supervisor := launcherFile(fds[0], "service supervisor", true)
	defer supervisor.Close()
	child := os.NewFile(uintptr(fds[1]), "service IPC")
	defer child.Close()
	cmd := exec.CommandContext(ctx, entry, "serve")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	env := cmd.Environ()
	for key, value := range config {
		switch strings.ToUpper(key) {
		case "PATH", "T3CODE_HOME", "T3_BOOT_SERVICE_UNIT", "T3_SERVICE_LAUNCHER_CONTEXT", "NODE_CHANNEL_FD":
			continue
		}
		env = append(env, key+"="+value)
	}
	lan, explicit := config["T3CODE_LAN"]
	if !explicit {
		lan, explicit = os.LookupEnv("T3CODE_LAN")
	}
	if !explicit {
		env = append(env, "T3CODE_LAN=true")
	} else if value, valid := doctorBool(lan); valid {
		env = append(env, "T3CODE_LAN="+strconv.FormatBool(value))
	}
	info := object{"protocol": 4, "childVersion": state.ActiveVersion}
	if len(state.Update) > 0 {
		info["update"] = state.Update
	}
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	cmd.Env = append(env, "T3CODE_HOME="+base, "T3_SERVICE_LAUNCHER_CONTEXT="+string(data), "NODE_CHANNEL_FD=3")
	cmd.ExtraFiles = []*os.File{child}
	cmd.Cancel = func() error {
		if _, err := io.WriteString(supervisor, "{\"type\":\"stop\"}\n"); err == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 15 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	child.Close()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, supervisor)
	}()
	err = cmd.Wait()
	_ = supervisor.Close()
	<-drained
	return err
}
