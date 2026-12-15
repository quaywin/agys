package cmd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/session"
)

func TestBuildResumeAgyArgs(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	convID := "test-conv-999"
	savedFlags := []string{"--dangerously-skip-permissions", "--model=flash"}
	_ = session.SaveSessionFlags(convID, savedFlags)

	// Case 1: No extra args passed -> should restore saved flags
	args1 := buildResumeAgyArgs(convID, nil)
	expected1 := []string{"--conversation=" + convID, "--dangerously-skip-permissions", "--model=flash"}
	if !reflect.DeepEqual(args1, expected1) {
		t.Errorf("Case 1 failed: expected %v, got %v", expected1, args1)
	}

	// Case 2: Extra args passed overriding a flag -> should prioritize extra args
	extra2 := []string{"--model=pro"}
	args2 := buildResumeAgyArgs(convID, extra2)
	expected2 := []string{"--conversation=" + convID, "--dangerously-skip-permissions", "--model=pro"}
	if !reflect.DeepEqual(args2, expected2) {
		t.Errorf("Case 2 failed: expected %v, got %v", expected2, args2)
	}
}

func TestResumeCommandFlags(t *testing.T) {
	if resumeCmd.Use != "resume [index_or_project] [-- agy_flags]" {
		t.Errorf("unexpected Use string: %s", resumeCmd.Use)
	}

	allFlag := resumeCmd.Flag("all")
	if allFlag == nil || allFlag.Shorthand != "a" {
		t.Errorf("missing or invalid -a/--all flag")
	}

	projFlag := resumeCmd.Flag("project")
	if projFlag == nil || projFlag.Shorthand != "p" {
		t.Errorf("missing or invalid -p/--project flag")
	}

	noSlFlag := resumeCmd.Flag("no-statusline")
	if noSlFlag == nil {
		t.Errorf("missing --no-statusline flag on resumeCmd")
	}
}

func TestResumeCmd_UnifiedProfileSyncsCLISessionMarker(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("AGYS_NO_KEEPALIVE", "1")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("HERDR_SOCKET_PATH", "")
	t.Setenv("HERDR_PANE_ID", "")

	profName := "uni-resume-prof"
	profDir, err := profile.Create(profName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Simulate unified profile created/synced with only top-level marker (missing CLI marker)
	cliDir := filepath.Join(profDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(cliDir, 0700)
	_ = os.WriteFile(filepath.Join(cliDir, "antigravity-oauth-token-unified"),
		[]byte(`{"token":{"access_token":"uni-acc","refresh_token":"uni-ref","expiry":"2099-01-01T00:00:00Z"},"auth_method":"consumer","unified":true,"id_token_email":"uni@example.com"}`),
		0600)
	_ = os.WriteFile(profile.GetUnifiedSessionMarkerPath(profDir), []byte{}, 0600)

	convID := "conv-uni-123"
	convDir := filepath.Join(cliDir, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(convDir, 0700); err != nil {
		t.Fatalf("MkdirAll convDir failed: %v", err)
	}
	_ = os.WriteFile(filepath.Join(convDir, "transcript.jsonl"),
		[]byte(`{"content":"<USER_REQUEST>\nhello unified resume\n</USER_REQUEST>"}`+"\n"),
		0600)

	// Fake agy verifying CLI unified session marker + AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true
	fakeBinDir := filepath.Join(tempHome, ".local", "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeAgyPath := filepath.Join(fakeBinDir, "agy")
	fakeScript := `#!/bin/sh
set -e
[ "$AGY_CLI_FORCE_FILE_TOKEN_STORAGE" = "true" ]
[ -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified-session" ]
[ -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified" ]
exit 0
`
	if err := os.WriteFile(fakeAgyPath, []byte(fakeScript), 0755); err != nil {
		t.Fatalf("write fake agy failed: %v", err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	origAll, origProj, origProf, origLimit := resumeAll, resumeProject, resumeProfile, resumeLimit
	origInter, origJSON, origNoSL := resumeInteractive, resumeJSON, resumeNoStatusLine
	t.Cleanup(func() {
		resumeAll, resumeProject, resumeProfile, resumeLimit = origAll, origProj, origProf, origLimit
		resumeInteractive, resumeJSON, resumeNoStatusLine = origInter, origJSON, origNoSL
	})

	resumeAll = true
	resumeProject = ""
	resumeProfile = ""
	resumeLimit = 20
	resumeInteractive = false
	resumeJSON = false
	resumeNoStatusLine = false

	resumeCmd.SetContext(context.Background())
	if err := resumeCmd.RunE(resumeCmd, []string{"1"}); err != nil {
		t.Fatalf("resumeCmd.RunE failed: %v", err)
	}
}
