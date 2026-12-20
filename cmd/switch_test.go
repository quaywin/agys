package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestHandleProfileSwitchTransition_MigratesAndPreservesFlags(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	srcDir, err := profile.Create("work")
	if err != nil {
		t.Fatal(err)
	}
	dstDir, err := profile.Create("personal")
	if err != nil {
		t.Fatal(err)
	}
	if err := profile.WriteTokenToProfile(dstDir, `{"token":{"access_token":"tok-personal"}}`); err != nil {
		t.Fatal(err)
	}

	convID := "conv-switch-001"
	srcBrain := filepath.Join(srcDir, ".gemini", "antigravity-cli", "brain", convID)
	if err := os.MkdirAll(srcBrain, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcBrain, "transcript.jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}

	req := &profile.SwitchRequest{
		TargetProfile: "personal",
		SessionID:     convID,
		RequestedAt:   time.Now(),
	}
	nextProf, nextArgs, err := handleProfileSwitchTransition(
		"work",
		req,
		tempHome,
		"",
		time.Now().Add(-time.Minute),
		[]string{"-c", "-i", "initial prompt", "--model", "gemini-4-neon", "--effort=xhigh", "--sandbox", "--", "positional prompt"},
	)
	if err != nil {
		t.Fatalf("handleProfileSwitchTransition failed: %v", err)
	}
	if nextProf != "personal" {
		t.Errorf("expected nextProf=personal, got %q", nextProf)
	}
	joined := strings.Join(nextArgs, " ")
	if !strings.Contains(joined, "--conversation="+convID) || !strings.Contains(joined, "--sandbox") ||
		strings.Contains(joined, " -c") || strings.Contains(joined, "-i") || strings.Contains(joined, "initial prompt") ||
		strings.Contains(joined, "--model") || strings.Contains(joined, "gemini-4-neon") || strings.Contains(joined, "--effort") ||
		strings.Contains(joined, "positional prompt") {
		t.Errorf("unexpected nextArgs: %v", nextArgs)
	}
	if _, err := os.Stat(filepath.Join(dstDir, ".gemini", "antigravity-cli", "brain", convID)); err != nil {
		t.Errorf("expected migrated brain dir in destination profile: %v", err)
	}
}

func TestHandleProfileSwitchTransition_ZeroTurnFreshSession(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	if _, err := profile.Create("work"); err != nil {
		t.Fatal(err)
	}
	dstDir, err := profile.Create("personal")
	if err != nil {
		t.Fatal(err)
	}
	if err := profile.WriteTokenToProfile(dstDir, `{"token":{"access_token":"tok-personal"}}`); err != nil {
		t.Fatal(err)
	}

	req := &profile.SwitchRequest{
		TargetProfile: "personal",
		SessionID:     "conv-never-saved",
		RequestedAt:   time.Now(),
	}
	nextProf, nextArgs, err := handleProfileSwitchTransition(
		"work",
		req,
		tempHome,
		"",
		time.Now(),
		[]string{"--continue", "--sandbox"},
	)
	if err != nil {
		t.Fatalf("expected graceful fresh switch for 0-turn session, got error: %v", err)
	}
	if nextProf != "personal" {
		t.Errorf("expected nextProf=personal, got %q", nextProf)
	}
	joined := strings.Join(nextArgs, " ")
	if strings.Contains(joined, "--conversation") || strings.Contains(joined, "--continue") || !strings.Contains(joined, "--sandbox") {
		t.Errorf("unexpected nextArgs for fresh switch: %v", nextArgs)
	}
}

func TestSwitchCmd_OutsideAndInsideSession(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	if _, err := profile.Create("work"); err != nil {
		t.Fatal(err)
	}
	dstDir, err := profile.Create("personal")
	if err != nil {
		t.Fatal(err)
	}
	if err := profile.WriteTokenToProfile(dstDir, `{"token":{"access_token":"tok-personal"}}`); err != nil {
		t.Fatal(err)
	}

	t.Setenv(profile.SwitchFileEnvVar, "")
	if err := switchCmd.RunE(switchCmd, []string{"personal"}); err == nil {
		t.Errorf("expected error when run outside an agys session")
	}

	switchFile := filepath.Join(tempHome, "switch.json")
	t.Setenv(profile.SwitchFileEnvVar, switchFile)
	t.Setenv("AGYS_PROFILE", "work")

	if err := switchCmd.RunE(switchCmd, []string{"personal"}); err != nil {
		t.Fatalf("switchCmd failed inside session: %v", err)
	}
	req, err := profile.ReadSwitchRequest(switchFile)
	if err != nil || req == nil || req.TargetProfile != "personal" {
		t.Fatalf("expected SwitchRequest(personal), got (%+v, %v)", req, err)
	}
}
