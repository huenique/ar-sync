//go:build !windows

package node

import "os/exec"

// NoWindow is a no-op outside Windows.
func NoWindow(c *exec.Cmd) *exec.Cmd { return c }
