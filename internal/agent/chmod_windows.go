//go:build windows

package agent

import (
	"os"
	"syscall"
)

func entryPermInfo(full string, info os.FileInfo) (uint32, bool) {
	perm := fileModeToPOSIX(info.Mode())
	readOnly := info.Mode().Perm()&0o200 == 0
	if p, err := syscall.UTF16PtrFromString(full); err == nil {
		if attrs, aerr := syscall.GetFileAttributes(p); aerr == nil {
			readOnly = attrs&syscall.FILE_ATTRIBUTE_READONLY != 0
		}
	}
	if readOnly {
		perm &^= 0o222
	}
	return perm, readOnly
}

func applyChmod(resolved string, _ os.FileInfo, mode *uint32, readOnly *bool) error {
	var ro bool
	if readOnly != nil {
		ro = *readOnly
	} else {
		ro = (*mode & 0o200) == 0
	}
	p, err := syscall.UTF16PtrFromString(resolved)
	if err != nil {
		return err
	}
	attrs, err := syscall.GetFileAttributes(p)
	if err != nil {
		return err
	}
	if ro {
		attrs |= syscall.FILE_ATTRIBUTE_READONLY
	} else {
		attrs &^= syscall.FILE_ATTRIBUTE_READONLY
	}
	return syscall.SetFileAttributes(p, attrs)
}
