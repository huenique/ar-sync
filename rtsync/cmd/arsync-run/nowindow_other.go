//go:build !windows

package main

import "os/exec"

func noWindow(*exec.Cmd) {}
