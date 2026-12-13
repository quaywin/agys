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

	cliTokenPath := filepath.Join(tempDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(cliTokenPath), 0700)
	dummyToken := `{"token":{"access_token":"test-token","refresh_token":"test-refresh"}}`
	_ = os.WriteFile(cliTokenPath, []byte(dummyToken), 0600)

	err := SyncAllTokenLocations(tempDir)
	if err != nil {
		t.Fatalf("SyncAllTokenLocations failed: %v", err)
	}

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
