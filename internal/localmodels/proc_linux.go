//go:build linux

package localmodels

import "syscall"

// setDeathSignal kills llama-server when the Dixie process that started it dies (Linux only; elsewhere an
// orphan is taken over by the next process that needs the model, and stopped when idle).
func setDeathSignal(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
