package server

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// Match the release's filesystem operation and underlying OS error in RPC failures.
type configWriteError struct {
	error
	method, op, path, actual string
}

func configWriteCause(err error, path string) object {
	var e *configWriteError
	if !errors.As(err, &e) {
		return reviewFileCause(err, "writeFile", path)
	}
	cause := reviewFileCause(e.error, e.method, e.path)
	cause["cause"] = fileCause(e.error, e.op, e.actual)
	return cause
}

func writeConfigFileAtomically(path string, data []byte) error {
	return writeFileAtomically(path, data, 0600)
}

// A zero creation mode leaves new files at the process umask, like os.WriteFile(path, data, 0666).
func writeFileAtomically(path string, data []byte, creationMode os.FileMode) error {
	target, err := settingsFileTarget(path)
	if err != nil {
		return &configWriteError{err, "readLink", "readlink", path, path}
	}
	dir := filepath.Dir(target)
	if err = os.MkdirAll(dir, 0777); err != nil {
		return &configWriteError{err, "makeDirectory", "mkdir", dir, dir}
	}
	prefix := filepath.Join(dir, "t3-write-")
	var tempDir string
	for {
		tempDir = prefix + rand.Text()[:6]
		err = os.Mkdir(tempDir, 0700)
		if !errors.Is(err, os.ErrExist) {
			break
		}
	}
	if err != nil {
		return &configWriteError{err, "makeTempDirectory", "mkdtemp", prefix, tempDir}
	}
	defer os.Remove(tempDir)
	temp := filepath.Join(tempDir, "contents.tmp")
	defer os.Remove(temp)
	if err := writeConfigContents(temp, target, data, creationMode); err != nil {
		return err
	}
	if err = renameConfigFile(temp, target); err != nil {
		return &configWriteError{err, "rename", "rename", temp, temp}
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err == nil {
		defer d.Close()
		err = d.Sync()
	}
	if err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) && !errors.Is(err, syscall.ENOSYS) {
		return err
	}
	return nil
}

func writeConfigContents(temp, target string, data []byte, creationMode os.FileMode) (err error) {
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		return &configWriteError{err, "open", "open", temp, temp}
	}
	defer func() {
		if closed := f.Close(); err == nil {
			err = closed
		}
	}()
	if _, err = f.Write(data); err != nil {
		return &configWriteError{err, "write", "write", temp, temp}
	}
	if runtime.GOOS != "windows" {
		mode := creationMode
		info, e := os.Stat(target)
		if e == nil {
			mode = info.Mode().Perm()
		} else if !errors.Is(e, os.ErrNotExist) {
			return &configWriteError{e, "stat", "stat", target, target}
		}
		if mode != 0 || e == nil {
			if err = f.Chmod(mode); err != nil {
				return &configWriteError{err, "chmod", "chmod", temp, temp}
			}
		}
	}
	return f.Sync()
}

func renameConfigFile(temp, target string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(temp, target)
	}
	before, statErr := os.Stat(target)
	first := os.Rename(temp, target)
	// Win32 access denied, sharing violation and lock violation may be transient.
	locked := func(err error) bool {
		return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.Errno(32)) || errors.Is(err, syscall.Errno(33))
	}
	if !locked(first) || statErr != nil && !errors.Is(statErr, os.ErrNotExist) || before != nil && before.Mode().Perm()&0200 == 0 {
		return first
	}
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		current, err := os.Stat(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) || (before == nil) != (current == nil) {
			break
		}
		if before != nil && (!os.SameFile(before, current) || before.Size() != current.Size() || before.ModTime().UnixMilli() != current.ModTime().UnixMilli()) {
			break
		}
		if err = os.Rename(temp, target); !locked(err) {
			return err
		}
	}
	return first
}
