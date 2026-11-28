package services

import (
	"os"
	"path/filepath"
	"sync"
)

var (
	restartMu      sync.RWMutex
	restartHandler func()
)

// SetRestartHandler registers the server shutdown + self-re-exec trigger used after self-updates.
func SetRestartHandler(fn func()) {
	restartMu.Lock()
	restartHandler = fn
	restartMu.Unlock()
}

// HasRestartHandler reports whether an in-process restart handler is registered.
func HasRestartHandler() bool {
	restartMu.RLock()
	ok := restartHandler != nil
	restartMu.RUnlock()
	return ok
}

// RequestRestart triggers the registered server restart handler if available.
func RequestRestart() bool {
	restartMu.RLock()
	fn := restartHandler
	restartMu.RUnlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

func resolveRestartExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if eval, evalErr := filepath.EvalSymlinks(exe); evalErr == nil {
		exe = eval
	}
	return exe, nil
}
