//go:build windows

package services

import (
	"os"
	"os/exec"
)

// CanAutoRestart is true because the replacement is launched under the
// in-binary Windows supervisor, which owns the child lifetime and Ctrl+C.
func CanAutoRestart() bool { return true }

// RestartSelf launches the updated binary in supervisor mode.  The supervisor
// stays attached to the invoking console and terminates its child on Ctrl+C,
// avoiding an orphaned Microbase process after an in-place update.
func RestartSelf() error {
	exe, err := resolveRestartExecutable()
	if err != nil {
		return err
	}
	args := append([]string{"__restart-supervisor"}, os.Args[1:]...)
	cmd := exec.Command(exe, args...)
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
