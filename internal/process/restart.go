// Package process provides process handoff for Ori command entrypoints.
package process

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// Restart relaunches the current executable with its original arguments after
// the caller has stopped its workers and released process-owned resources.
// On Windows the caller must return from main after a successful handoff.
func Restart() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		cmd := exec.Command(exe, os.Args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}
