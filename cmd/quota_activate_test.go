package cmd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
)

func TestQuotaActivateCommandRegistered(t *testing.T) {
	foundActivate := false
	for _, sub := range quotaCmd.Commands() {
		if sub.Name() == "activate" {
			foundActivate = true
			for _, flagName := range []string{"dry-run", "force", "json"} {
				if sub.Flags().Lookup(flagName) == nil {
					t.Errorf("expected --%s flag on `agys quota activate`", flagName)
				}
			}
		}
	}
	if !foundActivate {
		t.Fatalf("expected `activate` subcommand registered under `quota`")
	}

	foundHidden := false
	for _, sub := range rootCmd.Commands() {
		if sub.Name() == "__activate-weekly" {
			foundHidden = true
			if !sub.Hidden {
				t.Errorf("expected __activate-weekly to be hidden")
			}
		}
	}
	if !foundHidden {
		t.Fatalf("expected hidden `__activate-weekly` command registered under root")
	}

	if autoCmd.Flags().Lookup("activate") == nil {
		t.Errorf("expected --activate flag on `agys auto`")
	}

	if hasAutoActivate(context.Background()) {
		t.Errorf("expected hasAutoActivate=false on plain context")
	}
	if !hasAutoActivate(withAutoActivate(context.Background())) {
		t.Errorf("expected hasAutoActivate=true on wrapped context")
	}

	act, fail := summarizeActivationOutcomes([]profile.ProfileActivationResult{
		{ProfileName: "a", Status: profile.ActivationStatusFailed},
		{ProfileName: "b", Status: profile.ActivationStatusAlreadyActive},
	})
	if act != 0 || fail != 1 {
		t.Errorf("expected (0, 1), got (%d, %d)", act, fail)
	}

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	prevDry, prevJSON := quotaActivateDryRun, quotaActivateJSON
	quotaActivateDryRun, quotaActivateJSON = true, false
	defer func() {
		quotaActivateDryRun, quotaActivateJSON = prevDry, prevJSON
	}()

	if err := quotaActivateCmd.RunE(quotaActivateCmd, nil); err != nil {
		t.Fatalf("expected dry-run with no profiles to succeed, got %v", err)
	}
}
