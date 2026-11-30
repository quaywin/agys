//go:build !windows

package profile

import (
	"context"
	"os/exec"
	"syscall"
)

// newMcpCommand builds the command for an MCP stdio probe in its own process
// group so lingering children (e.g. npx -> node) die with the probe.
func newMcpCommand(ctx context.Context, command string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// killMcpProcess terminates the probe's whole process group, falling back to
// killing the direct child only.
func killMcpProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err == nil {
		return
	}
	_ = cmd.Process.Kill()
}
