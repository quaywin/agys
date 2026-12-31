//go:build !windows

package updater

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSpawnDetachedProcess_ReapsAndClosesLogFD(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "detached.log")

	const count = 5
	for i := 0; i < count; i++ {
		if err := SpawnDetachedProcess("/bin/sh", []string{"-c", "echo detached-ok"}, logPath); err != nil {
			t.Fatalf("SpawnDetachedProcess failed on iteration %d: %v", i, err)
		}
	}

	// Wait for the detached children to write output, exit, and be reaped by Wait().
	deadline := time.Now().Add(3 * time.Second)
	selfPPID := strconv.Itoa(os.Getpid())
	for {
		data, _ := os.ReadFile(logPath)
		lines := strings.Count(string(data), "detached-ok")

		psCmd := exec.Command("ps", "-eo", "pid=,ppid=,stat=")
		psOut, psErr := psCmd.Output()
		if psErr != nil {
			t.Fatalf("ps failed: %v", psErr)
		}
		psPID := strconv.Itoa(psCmd.Process.Pid)
		hasUnreapedChild := false
		for _, line := range strings.Split(string(psOut), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[1] == selfPPID && fields[0] != psPID {
				hasUnreapedChild = true
				break
			}
		}

		if lines == count && !hasUnreapedChild {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for detached children to exit and be reaped: lines=%d/%d hasUnreapedChild=%v", lines, count, hasUnreapedChild)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify the parent process closed its copy of logPath (no leaked FDs).
	if _, lookErr := exec.LookPath("lsof"); lookErr != nil {
		t.Log("lsof not available; skipping open FD assertion")
		return
	}
	lsofOut, err := exec.Command("lsof", "-n", "-P", "-p", selfPPID).Output()
	if err != nil {
		t.Fatalf("lsof failed: %v", err)
	}
	if strings.Contains(string(lsofOut), logPath) {
		t.Fatalf("parent process still holds open descriptor to %s:\n%s", logPath, string(lsofOut))
	}
}
