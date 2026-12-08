package server

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func linkCodexSessionsDirectory(target, link string) error {
	err := os.Symlink(target, link)
	if !errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		return err
	}
	local := strings.TrimPrefix(target, `\\?\`)
	if volume := filepath.VolumeName(local); len(volume) != 2 || volume[1] != ':' {
		return err
	}
	if err := createCodexSessionsJunction(local, link); err != nil {
		return &os.LinkError{Op: "junction", Old: target, New: link, Err: err}
	}
	return nil
}

func createCodexSessionsJunction(target, link string) error {
	substitute, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return err
	}
	display, err := windows.UTF16FromString(target)
	if err != nil {
		return err
	}
	size := 16 + 2*(len(substitute)+len(display))
	if size > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}
	// A mount-point reparse buffer stores offsets and lengths in bytes.
	// Both names are null terminated, but their lengths exclude the terminators.
	buffer := make([]byte, 16, size)
	binary.LittleEndian.PutUint32(buffer[0:], windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(buffer[4:], uint16(size-8))
	binary.LittleEndian.PutUint16(buffer[10:], uint16(2*(len(substitute)-1)))
	binary.LittleEndian.PutUint16(buffer[12:], uint16(2*len(substitute)))
	binary.LittleEndian.PutUint16(buffer[14:], uint16(2*(len(display)-1)))
	for _, name := range [][]uint16{substitute, display} {
		for _, ch := range name {
			buffer = binary.LittleEndian.AppendUint16(buffer, ch)
		}
	}

	tmp, err := os.MkdirTemp(filepath.Dir(link), ".sessions-junction-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	path, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	var returned uint32
	err = windows.DeviceIoControl(handle, windows.FSCTL_SET_REPARSE_POINT, &buffer[0], uint32(len(buffer)), nil, 0, &returned, nil)
	windows.CloseHandle(handle)
	if err != nil {
		return err
	}
	return os.Rename(tmp, link)
}
