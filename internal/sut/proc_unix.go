//go:build unix

package sut

import (
	"os/exec"
	"syscall"
)

// SetProcessGroup places cmd in its own process group so its entire tree can
// be terminated cleanly.
func SetProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// SignalGroup signals the whole process group, so that the children of a
// wrapper such as `go run` or `npm start` stop too.
func SignalGroup(cmd *exec.Cmd, kill bool) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		_ = cmd.Process.Signal(sig)
	}
}
