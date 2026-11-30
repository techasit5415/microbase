//go:build !windows

package main

// Kept for command parsing parity; Unix restarts with syscall.Exec instead.
func runRestartSupervisor(_ []string) {}
