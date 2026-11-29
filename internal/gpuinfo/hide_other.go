//go:build !windows

package gpuinfo

import "os/exec"

func hideWindow(*exec.Cmd) {}
