//go:build windows

package localmodels

import (
	"fmt"
	"syscall"
	"unsafe"
)

// checkFree refuses a download that would leave less than need bytes free on dir's disk.
func checkFree(dir string, need int64) error {
	k := syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return nil
	}
	var free uint64
	if r, _, _ := k.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0); r == 0 {
		return nil // unknown: let the download try
	}
	if int64(free) < need {
		return fmt.Errorf("%s has %d MB free, the model needs %d MB", dir, free>>20, need>>20)
	}
	return nil
}

// FreeBytes is the free space on dir's disk (dir or its nearest existing parent).
func FreeBytes(dir string) (int64, error) {
	k := syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")
	for d := dir; ; d = parentDir(d) {
		p, err := syscall.UTF16PtrFromString(d)
		if err != nil {
			return 0, err
		}
		var free uint64
		if r, _, _ := k.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0); r != 0 {
			return int64(free), nil
		}
		if parentDir(d) == d {
			return 0, fmt.Errorf("no free-space figure for %s", dir)
		}
	}
}
