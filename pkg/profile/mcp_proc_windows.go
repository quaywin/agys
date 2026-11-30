//go:build windows

package profile

import (
	"context"
	"os/exec"
)

// newMcpCommand builds the command for an MCP stdio probe (no process group on Windows).
func newMcpCommand(ctx context.Context, command string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, command, args...)
}

// killMcpProcess terminates the probe process (child processes may linger on Windows).
func killMcpProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
