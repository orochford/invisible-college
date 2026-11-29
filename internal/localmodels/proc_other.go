//go:build !linux && !windows

package localmodels

import "syscall"

func setDeathSignal(*syscall.SysProcAttr) {}
