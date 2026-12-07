package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureOnboardingCompleted(t *testing.T) {
	tempDir := t.TempDir()

	err := EnsureOnboardingCompleted(tempDir)
	if err != nil {
		t.Fatalf("EnsureOnboardingCompleted failed: %v", err)
	}

	stateFile := filepath.Join(tempDir, ".gemini", "antigravity-cli", "antigravity_state.pbtxt")
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("failed to read state file: %v", err)
	}

	if !strings.Contains(string(data), "AGENT_ONBOARDING_STATE_COMPLETED") {
		t.Errorf("expected AGENT_ONBOARDING_STATE_COMPLETED in state file, got: %s", string(data))
	}
}

func TestSyncAllTokenLocations(t *testing.T) {
	tempDir := t.TempDir()

	// Write token in only one location
	cliTokenPath := filepath.Join(tempDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(cliTokenPath), 0700)
	dummyToken := `{"token":{"access_token":"test-token","refresh_token":"test-refresh"}}`
	_ = os.WriteFile(cliTokenPath, []byte(dummyToken), 0600)

	// Run sync
	err := SyncAllTokenLocations(tempDir)
	if err != nil {
		t.Fatalf("SyncAllTokenLocations failed: %v", err)
	}

	// Verify all target files are created with token content
	checkPaths := []string{
		filepath.Join(tempDir, ".gemini", "antigravity", "antigravity-oauth-token"),
		filepath.Join(tempDir, ".gemini", "jetski-standalone-oauth-token"),
		filepath.Join(tempDir, ".gemini", "oauth_creds.json"),
	}

	for _, p := range checkPaths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("expected file %s to exist: %v", p, err)
		}
		if !strings.Contains(string(data), "test-token") {
			t.Errorf("expected token in %s, got: %s", p, string(data))
		}
	}
}

func TestRemoteDaemonMetadata(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "remote-test"
	profileDir, err := Create(profileName)
	if err != nil {
		t.Fatalf("failed to create test profile: %v", err)
	}

	// 1. Initially no daemon running
	info, running, err := GetRemoteDaemonInfo(profileName)
	if err != nil {
		t.Fatalf("GetRemoteDaemonInfo failed: %v", err)
	}
	if running || info != nil {
		t.Errorf("expected no daemon running, got %v", info)
	}

	// 2. Save daemon metadata
	testInfo := &RemoteDaemonInfo{
		Profile: profileName,
		PID:     os.Getpid(), // current process is guaranteed alive
		Port:    4400,
		Name:    "test-machine",
	}
	err = SaveRemoteDaemonInfo(profileDir, testInfo)
	if err != nil {
		t.Fatalf("SaveRemoteDaemonInfo failed: %v", err)
	}

	// 3. Read back active info
	info, running, err = GetRemoteDaemonInfo(profileName)
	if err != nil {
		t.Fatalf("GetRemoteDaemonInfo failed: %v", err)
	}
	if !running || info == nil {
		t.Fatalf("expected running daemon info, got nil")
	}
	if info.Profile != profileName || info.Port != 4400 || info.Name != "test-machine" {
		t.Errorf("unexpected daemon info: %+v", info)
	}

	// 4. List running daemons
	list, err := ListRunningRemoteDaemons()
	if err != nil {
		t.Fatalf("ListRunningRemoteDaemons failed: %v", err)
	}
	if len(list) != 1 || list[0].Profile != profileName {
		t.Errorf("expected 1 running daemon, got %v", list)
	}

	// 5. Remove daemon info
	err = RemoveRemoteDaemonInfo(profileDir)
	if err != nil {
		t.Fatalf("RemoveRemoteDaemonInfo failed: %v", err)
	}

	info, running, err = GetRemoteDaemonInfo(profileName)
	if err != nil {
		t.Fatalf("GetRemoteDaemonInfo failed: %v", err)
	}
	if running || info != nil {
		t.Errorf("expected no daemon running after removal, got %v", info)
	}
}
