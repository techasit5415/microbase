//go:build windows

package services

import (
	"os"
	"os/exec"
)

// RestartSelf spawns the updated binary on Windows and exits the current process.
func RestartSelf() error {
	exe, err := resolveRestartExecutable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
