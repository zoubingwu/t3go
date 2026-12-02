package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
	"modernc.org/sqlite"
)

func decodeServiceUnit(raw []byte) string {
	if len(raw) < 2 || raw[0] != 0xff || raw[1] != 0xfe {
		return string(raw)
	}
	chars := make([]uint16, (len(raw)-2)/2)
	for i := range chars {
		chars[i] = binary.LittleEndian.Uint16(raw[2+i*2:])
	}
	return string(utf16.Decode(chars))
}

var taskHomeArgument = regexp.MustCompile(`<Arguments>[^<]* "--base-dir" "([^"]*)"`)
var scheduledTaskSettings = regexp.MustCompile(`(?s)<Settings>.*?</Settings>`)

func withTaskSelectionLock(ctx context.Context, unit string, disable func() error) error {
	lock := unit + ".selection-lock"
	boot := time.Now().Add(-windows.DurationSinceBoot()).Round(time.Second).Unix()
	owner := fmt.Sprintf("%d.%d.%s", os.Getpid(), boot, uuid.NewString())
	candidate := lock + "." + owner
	if err := os.Mkdir(candidate, 0700); err != nil {
		return err
	}
	defer os.Remove(candidate)
	tag := filepath.Join(candidate, owner)
	if err := os.WriteFile(tag, nil, 0600); err != nil {
		return err
	}
	defer os.Remove(tag)
	until, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		err := os.Rename(candidate, lock)
		if err == nil {
			defer os.Remove(lock)
			defer os.Remove(filepath.Join(lock, owner))
			return disable()
		}
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission) && !errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
			return err
		}
		files, e := os.ReadDir(lock)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if len(files) == 1 {
			id := strings.Split(files[0].Name(), ".")
			pid, e := strconv.Atoi(id[0])
			if e != nil || pid <= 0 {
				return fmt.Errorf("invalid service selection lock owner")
			}
			earlier := false
			if len(id) > 1 {
				b, e := strconv.ParseInt(id[1], 10, 64)
				earlier = e == nil && (b-boot > 60 || boot-b > 60)
			}
			if earlier || !processAlive(pid) {
				_ = os.Remove(filepath.Join(lock, files[0].Name()))
			}
		}
		_ = os.Remove(lock)
		select {
		case <-until.Done():
			return until.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
func taskLauncherActive(ctx context.Context, path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	err := withMaintenanceDB(ctx, path, "rw", func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0; BEGIN EXCLUSIVE; ROLLBACK")
		return err
	})
	var busy *sqlite.Error
	if errors.As(err, &busy) && busy.Code()&255 == 5 {
		return true, nil
	}
	return false, err
}
func serviceUnitPath(_ context.Context, _ string) string {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" || (os.Getenv("USERNAME") == "" && os.Getenv("USERDOMAIN") == "") {
		return ""
	}
	return filepath.Join(local, "t3code", "t3code-task.xml")
}

func serviceUnitHome(b []byte) string {
	match := taskHomeArgument.FindStringSubmatch(decodeServiceUnit(b))
	if match == nil {
		return ""
	}
	name := strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(match[1])
	stem := strings.TrimRight(name, `\`)
	return stem + strings.Repeat(`\`, (len(name)-len(stem))/2)
}

func withDoctorServiceStopped(ctx context.Context, base string, operation func() error) (err error) {
	unit := serviceUnitPath(ctx, "")
	if unit == "" || os.Getenv("USERNAME") == "" {
		return operation()
	}
	b, e := os.ReadFile(unit)
	if e != nil {
		return operation()
	}
	name := serviceUnitHome(b)
	if name == "" {
		return operation()
	}
	left, e1 := os.Stat(name)
	right, e2 := os.Stat(base)
	if e1 != nil || e2 != nil || !os.SameFile(left, right) {
		return operation()
	}
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = os.Getenv("windir")
	}
	if root == "" {
		root = `C:\Windows`
	}
	tool := filepath.Join(root, "System32", "schtasks.exe")
	task := "t3code-" + os.Getenv("USERDOMAIN") + "-" + os.Getenv("USERNAME")
	command := func(ctx context.Context, verb string, extra ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, tool, append([]string{verb, "/TN", task}, extra...)...).Output()
	}
	failure := func(step string, err error) error {
		msg := "Background setup failed while " + step
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			msg += fmt.Sprintf(" (exit code %d)", exit.ExitCode())
		}
		return &doctorError{"BootServiceCommandError", msg + "."}
	}
	lock := filepath.Join(base, "runtime", "service-launcher.lock")
	running, e := taskLauncherActive(ctx, lock)
	if e != nil {
		return e
	}
	xml, e := command(ctx, "/Query", "/XML")
	restore := running || e == nil && !strings.Contains(scheduledTaskSettings.FindString(decodeServiceUnit(xml)), "<Enabled>false</Enabled>")
	if restore {
		defer func() {
			restoreCtx := context.WithoutCancel(ctx)
			_, restartErr := command(restoreCtx, "/Change", "/ENABLE")
			step := "enabling the scheduled task"
			if restartErr == nil {
				_, restartErr = command(restoreCtx, "/Run")
				step = "restarting the service after a failed update"
			}
			if err == nil && restartErr != nil {
				err = failure(step, restartErr)
			}
		}()
	}
	e = withTaskSelectionLock(ctx, unit, func() error {
		_, err := command(ctx, "/Change", "/DISABLE")
		if err == nil {
			return nil
		}
		_, qerr := command(ctx, "/Query", "/HRESULT")
		var ex *exec.ExitError
		if errors.As(qerr, &ex) && uint32(ex.ExitCode()) == 0x80070002 {
			return nil
		}
		return err
	})
	if e != nil && restore {
		return failure("disabling the scheduled task", e)
	}
	_, _ = command(ctx, "/End")
	wait, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	for {
		active, e := taskLauncherActive(wait, lock)
		if e != nil || !active {
			if e != nil && restore {
				return failure("stopping the installed service", e)
			}
			break
		}
		select {
		case <-wait.Done():
			if restore {
				return failure("stopping the installed service", wait.Err())
			}
			return operation()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return operation()
}

func serviceProblems(ctx context.Context, base string) []string {
	var problems []string
	task := "t3code-" + os.Getenv("USERDOMAIN") + "-" + os.Getenv("USERNAME")
	definition, ok := serviceProbe(ctx, filepath.Join(serviceSystemRoot(), "System32", "schtasks.exe"), "/Query", "/TN", task, "/XML")
	if !ok || strings.Contains(scheduledTaskSettings.FindString(definition), "<Enabled>false</Enabled>") {
		problems = append(problems, "service-disabled")
	}
	if active, _ := taskLauncherActive(ctx, filepath.Join(base, "runtime", "service-launcher.lock")); !active {
		problems = append(problems, "service-stopped")
	}
	return problems
}
