//go:build !unix

package sut

import "os/exec"

// SetProcessGroup is a no-op on non-Unix platforms.
func SetProcessGroup(*exec.Cmd) {}

// SignalGroup kills the process on non-Unix platforms.
func SignalGroup(cmd *exec.Cmd, _ bool) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
