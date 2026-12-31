//go:build !unix

package sut

import (
	"os"
	"os/exec"
)

// SetProcessGroup is a no-op on non-Unix platforms.
func SetProcessGroup(*exec.Cmd) {}

// SetDetached is a no-op on non-Unix platforms.
func SetDetached(*exec.Cmd) {}

// ProcessAlive reports whether pid is positive on non-Unix platforms.
func ProcessAlive(pid int) bool { return pid > 0 }

// LockFile is a no-op on non-Unix platforms without flock; returning nil
// ensures no unlocked lock file is left on disk to confuse liveness checks.
func LockFile(string) (*os.File, error) { return nil, nil }

// IsFileLocked returns false on non-Unix platforms without flock.
func IsFileLocked(string) bool { return false }

// SignalPID kills the process on non-Unix platforms.
func SignalPID(pid int, _ bool) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// SignalGroup kills the process on non-Unix platforms.
func SignalGroup(cmd *exec.Cmd, _ bool) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
