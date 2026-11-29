//go:build !windows

package backup

import "os/exec"

func hideWindow(*exec.Cmd) {}
