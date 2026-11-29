//go:build !windows

package localmodels

import (
	"fmt"
	"syscall"
)

// checkFree refuses a download that would leave less than need bytes free on dir's disk.
func checkFree(dir string, need int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return nil // unknown: let the download try
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	if free < need {
		return fmt.Errorf("%s has %d MB free, the model needs %d MB", dir, free>>20, need>>20)
	}
	return nil
}

// FreeBytes is the free space on dir's disk (dir or its nearest existing parent).
func FreeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	var err error
	for d := dir; ; d = parentDir(d) {
		if err = syscall.Statfs(d, &st); err == nil {
			return int64(st.Bavail) * int64(st.Bsize), nil
		}
		if parentDir(d) == d {
			return 0, err
		}
	}
}
