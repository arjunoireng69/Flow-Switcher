//go:build windows

package internal

import (
	"os"
	"syscall"
	"time"
)

// SetFileOrderedTimes sets CreationTime, LastAccessTime, and LastWriteTime on Windows NTFS
// so Explorer shows files in strict 01 -> 02 -> 03 -> 04 order regardless of sort column.
func SetFileOrderedTimes(path string, ts time.Time) {
	_ = os.Chtimes(path, ts, ts)
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	h, err := syscall.CreateFile(
		p,
		syscall.FILE_WRITE_ATTRIBUTES,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return
	}
	defer syscall.CloseHandle(h)
	ft := syscall.NsecToFiletime(ts.UnixNano())
	_ = syscall.SetFileTime(h, &ft, &ft, &ft)
}
