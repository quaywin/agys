package profile

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestRunCmdWithSignals_ContextCancel(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "test-runner-profile"
	profileDir, err := Create(profileName)
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel context after 100ms
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	// Run command with mock profile directory
	// Note: 'agy' might fail to find binary, but context cancellation logic should execute
	_ = RunCmdWithSignals(ctx, profileDir, "--version")
	duration := time.Since(start)

	if duration > 3*time.Second {
		t.Errorf("Expected command execution to cancel within 3s, took %v", duration)
	}
}

func TestRunCmdWithSwitchSignalsInDir_TriggersAndTerminates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh script")
	}

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("AGYS_REAL_HOME", tempHome)

	profileDir, err := Create("alpha")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// Place a fake `agy` executable ahead on PATH that sleeps until SIGTERM.
	binDir := filepath.Join(tempHome, "fakebin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	fakeAgy := filepath.Join(binDir, "agy")
	script := "#!/bin/sh\ntrap 'exit 0' TERM\nwhile :; do sleep 0.1; done\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	switchFile := filepath.Join(tempHome, "switch.json")
	go func() {
		time.Sleep(120 * time.Millisecond)
		_ = WriteSwitchRequest(switchFile, "beta", "conv-999")
	}()

	start := time.Now()
	req, _ := RunCmdWithSwitchSignalsInDir(context.Background(), profileDir, tempHome, switchFile)
	elapsed := time.Since(start)

	if req == nil || req.TargetProfile != "beta" || req.SessionID != "conv-999" {
		t.Fatalf("expected SwitchRequest(beta, conv-999), got %+v", req)
	}
	if elapsed > 3*time.Second {
		t.Errorf("expected swift termination on switch request, took %v", elapsed)
	}
}
