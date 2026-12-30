//go:build windows

package state

import (
	"syscall"
	"unsafe"
)

const (
	moveFileReplaceExisting = 0x1
	moveFileWriteThrough    = 0x8
)

var (
	kernel32DLL  = syscall.NewLazyDLL("kernel32.dll")
	moveFileExPr = kernel32DLL.NewProc("MoveFileExW")
)

// replaceFile atomically replaces dst with src on Windows without ever removing dst
// ahead of time, so a locked target preserves the existing state file intact.
func replaceFile(src, dst string) error {
	srcPtr, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	r1, _, e1 := moveFileExPr.Call(
		uintptr(unsafe.Pointer(srcPtr)),
		uintptr(unsafe.Pointer(dstPtr)),
		uintptr(moveFileReplaceExisting|moveFileWriteThrough),
	)
	if r1 == 0 {
		if e1 != nil && e1 != syscall.Errno(0) {
			return e1
		}
		return syscall.EACCES
	}
	return nil
}
