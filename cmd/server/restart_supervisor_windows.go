//go:build windows

package main

import (
	"os"
	"os/exec"
	"os/signal"
)

// runRestartSupervisor keeps an auto-restarted server in the same console
// lifecycle.  Ctrl+C is received here even if the child is busy starting, and
// Process.Kill guarantees that no server process is left behind.
func runRestartSupervisor(args []string) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Env = os.Stdin, os.Stdout, os.Stderr, os.Environ()
	if err := cmd.Start(); err != nil {
		return
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt)
	defer signal.Stop(quit)
	select {
	case <-quit:
		_ = cmd.Process.Kill()
		<-done
	case <-done:
	}
}
