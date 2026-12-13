//go:build !windows

package profile

import (
	"os"
	"os/exec"
	"syscall"
)

func setupProcessGroup(cmd *exec.Cmd) {
	// Do not set Setpgid: true to keep agy in terminal foreground process group
}

func terminateProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		_ = cmd.Process.Signal(sig)
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		_ = cmd.Process.Kill()
	}
}

// SetupDetachedProcess configures cmd to run in a new session detached from the parent terminal.
func SetupDetachedProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}

// IsProcessAlive reports whether pid corresponds to a live OS process.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

