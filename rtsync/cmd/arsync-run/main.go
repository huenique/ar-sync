// Command arsync-run starts one of ar-sync's PowerShell scripts with no
// window at all. Scheduled tasks and the toast link run powershell.exe
// through it: even -WindowStyle Hidden opens a console (or Windows Terminal)
// for a moment, which shows up as a flashing window on the shop laptops.
//
//	arsync-run.exe <script.ps1> [args...]
//
// Built with -ldflags -H=windowsgui, so this launcher has no console either.
// The script's exit code is passed through.
package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	args := append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", os.Args[1]}, os.Args[2:]...)
	cmd := exec.Command(ps, args...)
	cmd.Dir = filepath.Dir(os.Args[1])
	noWindow(cmd)
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		os.Exit(0)
	case errors.As(err, &ee):
		os.Exit(ee.ExitCode())
	default:
		os.Exit(1)
	}
}
