package node

import (
	"os/exec"
	"syscall"
)

// NoWindow makes a child process (ar-sync's PowerShell hooks) start without a
// console window: the sidecar has none, so Windows would open a new one.
func NoWindow(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c
}
