//go:build !windows

package services

import (
	"os"
	"syscall"
)

func CanAutoRestart() bool { return true }

// RestartSelf replaces the current process image in-place with the updated binary (same PID).
func RestartSelf() error {
	exe, err := resolveRestartExecutable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}
