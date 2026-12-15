package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestAddCmd_Registration(t *testing.T) {
	if addCmd.Name() != "add" {
		t.Errorf("expected command name 'add', got %q", addCmd.Name())
	}
	if !strings.Contains(addCmd.Short, "authenticate") {
		t.Errorf("expected Short description to mention authenticate, got %q", addCmd.Short)
	}
}

func TestAddCmd_InvalidArgs(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	// Case 1: missing profile name
	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"add"})
	if err := rootCmd.Execute(); err == nil {
		t.Errorf("expected error for missing profile argument")
	}

	// Case 2: reserved profile name "auto"
	rootCmd.SetArgs([]string{"add", "auto"})
	if err := rootCmd.Execute(); err == nil {
		t.Errorf("expected error when trying to add reserved name 'auto'")
	}

	// Case 3: invalid characters
	rootCmd.SetArgs([]string{"add", "invalid profile!"})
	if err := rootCmd.Execute(); err == nil {
		t.Errorf("expected error for profile name with spaces and special chars")
	}
}

func TestAddCmd_ExistingAuthenticatedProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profName := "existing-auth-profile"
	pDir, err := profile.Create(profName)
	if err != nil {
		t.Fatalf("failed to create profile: %v", err)
	}

	// Plant mock token so profile is considered authenticated
	tokPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(tokPath), 0700)
	_ = os.WriteFile(tokPath, []byte(`{"token":{"access_token":"mock-token"}}`), 0600)

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"add", profName})
	err = rootCmd.Execute()
	if err == nil {
		t.Fatalf("expected error adding profile that already exists and has a token")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("expected 'already exists' error, got %v", err)
	}
}

func TestAddCmd_ContextCancelCleanup(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // canceled context

	addCmd.SetContext(ctx)
	defer addCmd.SetContext(context.Background())

	err := addCmd.RunE(addCmd, []string{"cancel-prof"})
	if err == nil {
		t.Errorf("expected error on canceled context")
	}

	// Profile directory should be cleaned up on failure when no token exists
	pDir, _ := profile.GetProfileDir("cancel-prof")
	if _, statErr := os.Stat(pDir); !os.IsNotExist(statErr) {
		t.Errorf("expected incomplete profile directory %s to be cleaned up", pDir)
	}
}

func TestAddCmd_ExistingUnauthenticatedProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profName := "existing-unauth"
	pDir, err := profile.Create(profName)
	if err != nil {
		t.Fatalf("failed to create profile: %v", err)
	}

	// Cancel context so it doesn't hang launching agy, but verify it recognizes existing unauthenticated profile
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	addCmd.SetContext(ctx)
	defer addCmd.SetContext(context.Background())

	err = addCmd.RunE(addCmd, []string{profName})
	if err == nil {
		t.Errorf("expected error on timeout")
	}
	// For pre-existing profile, it should NOT delete the directory
	if _, statErr := os.Stat(pDir); os.IsNotExist(statErr) {
		t.Errorf("expected pre-existing unauthenticated profile directory to be preserved, but it was removed")
	}
}

func TestAddCmd_ExistingAuthenticatedProfile_Unified(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("HERDR_SOCKET_PATH", "")
	t.Setenv("HERDR_PANE_ID", "")

	profName := "existing-unified-profile"
	pDir, err := profile.Create(profName)
	if err != nil {
		t.Fatalf("failed to create profile: %v", err)
	}

	tokPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	_ = os.MkdirAll(filepath.Dir(tokPath), 0700)
	_ = os.WriteFile(tokPath, []byte(`{"token":{"access_token":"mock-uni"},"unified":true}`), 0600)

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"add", profName})
	err = rootCmd.Execute()
	if err == nil {
		t.Fatalf("expected error adding profile that already exists with unified token")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("expected 'already exists' error, got %v", err)
	}
}

func TestAddCmd_UnifiedAuthSavesProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("HERDR_SOCKET_PATH", "")
	t.Setenv("HERDR_PANE_ID", "")

	// Place a fake `agy` binary in <tempHome>/.local/bin so GetAgyPath/SanitizeProfilePath picks it up
	fakeBinDir := filepath.Join(tempHome, ".local", "bin")
	if err := os.MkdirAll(fakeBinDir, 0755); err != nil {
		t.Fatalf("failed to create fake bin dir: %v", err)
	}
	fakeAgyPath := filepath.Join(fakeBinDir, "agy")
	fakeScript := `#!/bin/sh
set -e
[ "$AGY_CLI_FORCE_FILE_TOKEN_STORAGE" = "true" ]
mkdir -p "$HOME/.gemini/antigravity-cli"
cat > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified" <<'EOF'
{"token":{"access_token":"uni-access","token_type":"Bearer","refresh_token":"uni-refresh","expiry":"2099-01-01T00:00:00Z"},"auth_method":"consumer","unified":true,"id_token_email":"tammy@example.com"}
EOF
: > "$HOME/.gemini/antigravity-unified-session"
exit 0
`
	if err := os.WriteFile(fakeAgyPath, []byte(fakeScript), 0755); err != nil {
		t.Fatalf("failed to write fake agy script: %v", err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	profName := "new-unified-prof"
	addCmd.SetContext(context.Background())
	if err := addCmd.RunE(addCmd, []string{profName}); err != nil {
		t.Fatalf("addCmd.RunE failed: %v", err)
	}

	pDir, err := profile.GetProfileDir(profName)
	if err != nil {
		t.Fatalf("GetProfileDir failed: %v", err)
	}
	if _, statErr := os.Stat(pDir); os.IsNotExist(statErr) {
		t.Fatalf("expected profile directory %s to be preserved, but it was removed", pDir)
	}
	if !profile.HasProfileToken(profName) {
		t.Errorf("expected HasProfileToken(%q) to be true after unified auth", profName)
	}
	profiles, err := profile.List()
	if err != nil {
		t.Fatalf("profile.List failed: %v", err)
	}
	foundInList := false
	for _, p := range profiles {
		if p == profName {
			foundInList = true
			break
		}
	}
	if !foundInList {
		t.Errorf("expected %q to appear in profile.List(), got %v", profName, profiles)
	}
	for _, p := range profile.GetUnifiedTokenFilePaths(pDir) {
		data, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(data), "uni-access") {
			t.Errorf("expected unified token synced at %s, got %q (err=%v)", p, string(data), err)
		}
	}
	settingsPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "settings.json")
	settingsData, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("expected settings.json at %s to exist even outside Herdr: %v", settingsPath, err)
	}
	if !strings.Contains(string(settingsData), "agys statusline-hook") {
		t.Errorf("expected settings.json to configure statusLine hook, got: %s", string(settingsData))
	}
}
