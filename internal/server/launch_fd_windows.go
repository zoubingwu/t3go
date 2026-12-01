package server

import (
	"encoding/binary"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// libuv passes extra Windows descriptors in the CRT table in STARTUPINFO.lpReserved2.
// Their indexes are not Win32 handles.
type launcherStartupInfo struct {
	size                                             uint32
	reserved, desktop, title                         *uint16
	x, y, width, height, xCount, yCount, fill, flags uint32
	show, tableSize                                  uint16
	table                                            *byte
	in, out, err                                     windows.Handle
}

var startupInfoProc = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetStartupInfoW")

func launcherFile(fd int, name string, ipc bool) *os.File {
	if fd < 0 {
		return nil
	}
	var info launcherStartupInfo
	startupInfoProc.Call(uintptr(unsafe.Pointer(&info)))
	var h windows.Handle
	if fd < 3 {
		h = ([3]windows.Handle{info.in, info.out, info.err})[fd]
	} else {
		if info.table == nil || info.tableSize < 4 {
			return nil
		}
		table := unsafe.Slice(info.table, int(info.tableSize))
		n := int64(binary.LittleEndian.Uint32(table))
		width := int64(unsafe.Sizeof(h))
		if int64(fd) >= n || 4+n*(1+width) > int64(len(table)) || table[4+fd]&1 == 0 {
			return nil
		}
		data := table[4+n+int64(fd)*width:]
		if width == 8 {
			h = windows.Handle(binary.LittleEndian.Uint64(data))
		} else {
			h = windows.Handle(binary.LittleEndian.Uint32(data))
		}
	}
	kind, e := windows.GetFileType(h)
	if e != nil || ipc && kind != windows.FILE_TYPE_PIPE {
		return nil
	}
	_ = windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, 0)
	return os.NewFile(uintptr(h), name)
}
