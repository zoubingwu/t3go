//go:build !windows

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
)

type userBootService struct{ home, base, unit, log, version string }

func (s userBootService) command(ctx context.Context, step string, args ...string) error {
	name := "launchctl"
	if runtime.GOOS == "linux" {
		name = "systemctl"
		args = append([]string{"--user"}, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, name, args...).Run(); err != nil {
		msg := "Background setup failed while " + step
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			msg += fmt.Sprintf(" (exit code %d)", exit.ExitCode())
		}
		return authCLIError("BootServiceCommandError", msg+".")
	}
	return nil
}

func (s userBootService) stop(ctx context.Context, remove bool) error {
	if runtime.GOOS == "darwin" {
		job := "gui/" + strconv.Itoa(os.Getuid()) + "/com.t3tools.t3code.service"
		bounded, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		if _, loaded := serviceProbe(bounded, "launchctl", "print", job); !loaded {
			return bounded.Err()
		}
		// Older launchctl releases lack bootout --wait. The job stays visible until teardown finishes.
		if err := exec.CommandContext(bounded, "launchctl", "bootout", job).Run(); err != nil {
			if _, loaded := serviceProbe(bounded, "launchctl", "print", job); loaded {
				return fmt.Errorf("stopping the installed launch agent: %w", err)
			}
		}
		for {
			if _, loaded := serviceProbe(bounded, "launchctl", "print", job); !loaded {
				return bounded.Err()
			}
			if !waitStorage(bounded, 50*time.Millisecond) {
				return bounded.Err()
			}
		}
	}
	if remove {
		return s.command(ctx, "stopping the service", "disable", "--now", "t3code.service")
	}
	return s.command(ctx, "stopping the installed service", "stop", "t3code.service")
}

func (s userBootService) activate(ctx context.Context) error {
	if runtime.GOOS == "darwin" {
		domain := "gui/" + strconv.Itoa(os.Getuid())
		_, _ = serviceProbe(ctx, "launchctl", "enable", domain+"/com.t3tools.t3code.service")
		return s.command(ctx, "starting the service", "bootstrap", domain, s.unit)
	}
	if err := s.command(ctx, "reloading the systemd user manager", "daemon-reload"); err != nil {
		return err
	}
	if err := s.command(ctx, "enabling the service", "enable", "t3code.service"); err != nil {
		return err
	}
	_, _ = serviceProbe(ctx, "systemctl", "--user", "reset-failed", "t3code.service")
	return s.command(ctx, "starting the service", "restart", "t3code.service")
}

func pinServiceExecutable(base, version, source string) (string, error) {
	dir := filepath.Join(base, "runtime", "versions", version)
	entry := filepath.Join(dir, "t3go")
	sentinel := filepath.Join(dir, ".install-complete")
	if info, err := os.Stat(entry); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 && serviceFileText(sentinel) == version {
		return entry, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	src, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.CreateTemp(dir, ".t3go-install-")
	if err != nil {
		return "", err
	}
	defer os.Remove(dst.Name())
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Chmod(0755)
	}
	if err == nil {
		err = dst.Sync()
	}
	closed := dst.Close()
	if err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(dst.Name(), entry)
	}
	if err == nil {
		err = writeConfigFileAtomically(sentinel, []byte(version+"\n"))
	}
	return entry, err
}

func (s userBootService) checkVersion(allow bool) error {
	state, err := readBootState(s.base)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.pending() {
		return authCLIError("BootServiceUpdatePendingError", "A remote server update is still pending. Wait for it to finish, then retry.")
	}
	if !allow && semver.Compare("v"+state.ActiveVersion, "v"+s.version) > 0 {
		return authCLIError("BootServiceDowngradeRefusedError", fmt.Sprintf("Refusing to replace t3@%s with older t3@%s. Run the command again with --allow-downgrade to continue.", state.ActiveVersion, s.version))
	}
	return nil
}

func defaultServiceAccess(base string) error {
	raw, entries, err := readServiceEnvironment(base)
	if err != nil {
		return err
	}
	if _, ok := entries["T3CODE_HOST"]; ok {
		return nil
	}
	if _, ok := entries["T3CODE_LAN"]; ok {
		return nil
	}
	s := strings.TrimRight(string(raw), "\r\n")
	if s != "" {
		s += "\n"
	}
	return writeConfigFileAtomically(filepath.Join(base, "service.env"), []byte(s+"T3CODE_LAN=false\n"))
}

func servicePath(source, base, version string) string {
	paths := strings.Split(os.Getenv("PATH"), ":")
	paths = append(paths, filepath.Dir(source), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	unique := make([]string, 0, len(paths))
	versions := filepath.Join(base, "runtime", "versions")
	for _, dir := range paths {
		if dir == "" || strings.IndexFunc(dir, func(r rune) bool { return r < 32 && r != '\t' && r != '\n' && r != '\r' }) >= 0 {
			continue
		}
		if filepath.Dir(dir) == versions {
			dir = filepath.Join(versions, version)
		}
		if !slices.Contains(unique, dir) {
			unique = append(unique, dir)
		}
	}
	return strings.Join(unique, ":")
}

func (s userBootService) install(ctx context.Context, cmd *cliArgs, old installedService) error {
	source, err := os.Executable()
	if err != nil {
		return err
	}
	if old.Installed && len(serviceProblems(ctx, s.base)) == 0 && !s.restartPending() && old.current(s.home, s.base, s.log, s.version) {
		if cmd.sub == "up" {
			return nil
		}
		description := "installed with"
		if cmd.sub == "update" {
			description = "using"
		}
		fmt.Printf("T3 Code service is already %s t3@%s (%s).\n", description, s.version, source)
		return nil
	}
	if err := s.checkVersion(cmd.enabled("--allow-downgrade")); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		if systemdUnsafe.MatchString(s.base) {
			return fmt.Errorf("unsupported systemd executable path in %s", s.base)
		}
		for _, problem := range serviceProblems(ctx, s.base) {
			if strings.HasPrefix(problem, "user-manager") || strings.HasPrefix(problem, "linger-") {
				return &bootPrerequisiteError{"[" + problem + "] " + serviceProblemText(problem, "", "")}
			}
		}
	}
	if !old.Installed {
		if err := defaultServiceAccess(s.base); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.log), 0700); err != nil {
		return err
	}
	entry, err := pinServiceExecutable(s.base, s.version, source)
	if err != nil {
		return err
	}
	unit := renderServiceUnit(decodeServiceUnit(old.raw), s.home, s.base, entry, s.log, servicePath(source, s.base, s.version))
	if old.Installed {
		if err := s.stopForRestart(ctx); err != nil {
			return err
		}
	}
	runtimeDir := filepath.Join(s.base, "runtime")
	state, _ := json.MarshalIndent(bootServiceState{Protocol: 4, ActiveVersion: s.version}, "", "  ")
	for _, file := range []struct {
		path string
		data []byte
	}{
		{filepath.Join(runtimeDir, ".restart-pending"), []byte(s.version + "\n")},
		{filepath.Join(runtimeDir, "service-state.json"), append(state, '\n')},
		{s.unit, []byte(unit)},
	} {
		if err := writeConfigFileAtomically(file.path, file.data); err != nil {
			return err
		}
	}
	if err := s.activate(ctx); err != nil {
		return err
	}
	if err := s.clearPending(); err != nil {
		return err
	}
	action := "installed"
	if old.Installed {
		action = "updated"
	}
	fmt.Printf("Service %s · t3@%s\nLog: %s\n", action, s.version, s.log)
	if !old.Installed && cmd.sub == "install" {
		fmt.Printf("Run `%s` to choose how your other devices reach it.\n", statusHint("up", cmd))
	}
	return nil
}

func (s userBootService) restartPending() bool {
	_, err := os.Stat(filepath.Join(s.base, "runtime", ".restart-pending"))
	return err == nil
}
func (s userBootService) clearPending() error {
	err := os.Remove(filepath.Join(s.base, "runtime", ".restart-pending"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

type bootPrerequisiteError struct{ reason string }

func (e *bootPrerequisiteError) Error() string { return e.reason }

func (s userBootService) restart(ctx context.Context) error {
	if err := s.stopForRestart(ctx); err != nil {
		return err
	}
	if err := s.activate(ctx); err != nil {
		return err
	}
	return s.clearPending()
}

func (s userBootService) stopForRestart(ctx context.Context) error {
	file := filepath.Join(s.base, "runtime", "desktop-update-restart")
	if err := writeConfigFileAtomically(file, nil); err == nil {
		defer os.Remove(file)
	}
	return s.stop(ctx, false)
}

func (s userBootService) change(ctx context.Context, cmd *cliArgs) error {
	old, err := readInstalledService(s.base, s.unit)
	if err != nil {
		return err
	}
	if cmd.sub == "update" {
		fmt.Println("`t3go service update` is deprecated: run `t3go update` to move to a newer release, or `t3go service install` to repair the service. Repairing now.")
	}
	if other := old.OtherBaseDir; other != nil {
		switch cmd.sub {
		case "restart":
			fmt.Printf("The T3 Code service serves %s, so it was not restarted. Pass `--base-dir %s` to restart it.\n", *other, quoteServiceHome(*other))
		case "uninstall":
			fmt.Printf("The T3 Code service serves %s, so it was not removed. Pass `--base-dir %s` to remove it.\n", *other, quoteServiceHome(*other))
		default:
			return otherServiceHomeError(s.base, *other)
		}
		return nil
	}
	if cmd.sub == "install" || cmd.sub == "update" {
		return s.install(ctx, cmd, old)
	}
	if !old.Installed || cmd.sub == "restart" && serviceUnitHome(old.raw) == "" {
		fmt.Println("T3 Code service is not installed.")
		return nil
	}
	if cmd.sub == "uninstall" {
		if err := s.stop(ctx, true); err != nil {
			return err
		}
		if err := os.Remove(s.unit); err != nil {
			return err
		}
		if runtime.GOOS == "linux" {
			if err := s.command(ctx, "reloading the systemd user manager", "daemon-reload"); err != nil {
				return err
			}
		}
		fmt.Println("Removed the T3 Code service.")
		return nil
	}
	if err := s.restart(ctx); err != nil {
		return err
	}
	onVersion := ""
	if old.InstalledVersion != nil {
		onVersion = " on t3@" + *old.InstalledVersion
	}
	fmt.Printf("Restarted the T3 Code service%s.\n", onVersion)
	return nil
}

func manageBootService(ctx context.Context, cmd *cliArgs, version, home, data, unit string) error {
	if unit == "" {
		return errors.New("T3 Code background service is unavailable on this machine")
	}
	s := userBootService{home: home, base: filepath.Dir(data), unit: unit, log: filepath.Join(data, "logs", "boot-service.log"), version: version}
	err := s.withLock(ctx, func() error { return s.change(ctx, cmd) })
	var prerequisite *bootPrerequisiteError
	if errors.As(err, &prerequisite) {
		return authCLIError("BootServicePrerequisiteError", prerequisite.reason)
	}
	return err
}

func (s userBootService) withLock(ctx context.Context, operation func() error) error {
	// The unit belongs to the user, including when competing callers specify different homes.
	parent := filepath.Dir(s.unit)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		if !waitStorage(ctx, 50*time.Millisecond) {
			return ctx.Err()
		}
	}
	return operation()
}
