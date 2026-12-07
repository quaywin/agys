package cmd

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
)

func TestEnableDisableCommandsAndCompletions(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := profile.Create("alpha"); err != nil {
		t.Fatalf("Create(alpha) failed: %v", err)
	}
	if _, err := profile.Create("beta"); err != nil {
		t.Fatalf("Create(beta) failed: %v", err)
	}
	if err := profile.SetCurrent("alpha"); err != nil {
		t.Fatalf("SetCurrent(alpha) failed: %v", err)
	}

	// Disable alpha via disableCmd
	if err := disableCmd.RunE(disableCmd, []string{"alpha"}); err != nil {
		t.Fatalf("disableCmd failed: %v", err)
	}
	if !profile.IsDisabled("alpha") {
		t.Fatalf("expected alpha to be disabled")
	}
	if curr, _ := profile.GetCurrent(); curr != "" {
		t.Errorf("expected default profile to be cleared after disabling alpha, got %q", curr)
	}

	// Completion checks
	disComp, _ := CompleteDisableProfileNames(disableCmd, nil, "")
	if len(disComp) != 1 || !strings.HasPrefix(disComp[0], "beta\t") {
		t.Errorf("expected only [beta] in disable completions, got %v", disComp)
	}
	enComp, _ := CompleteEnableProfileNames(enableCmd, nil, "")
	if len(enComp) != 1 || !strings.HasPrefix(enComp[0], "alpha\t") {
		t.Errorf("expected only [alpha] in enable completions, got %v", enComp)
	}
	allComp, _ := CompleteProfileNames(runCmd, nil, "")
	foundDisabledMarker := false
	for _, c := range allComp {
		if strings.HasPrefix(c, "alpha\t") && strings.Contains(c, "[disabled]") {
			foundDisabledMarker = true
		}
	}
	if !foundDisabledMarker {
		t.Errorf("expected [disabled] marker for alpha in CompleteProfileNames, got %v", allComp)
	}

	// Direct execution commands must reject disabled profile
	if err := runWithProfile(runCmd, "alpha", nil); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("expected runWithProfile(alpha) to fail because alpha is disabled, got %v", err)
	}
	if err := acpCmd.RunE(acpCmd, []string{"alpha"}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("expected acpCmd(alpha) to fail because alpha is disabled, got %v", err)
	}
	if err := runRemoteStart(remoteCmd, "alpha"); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("expected runRemoteStart(alpha) to fail because alpha is disabled, got %v", err)
	}
	if runtime.GOOS == "darwin" {
		if err := guiCmd.RunE(guiCmd, []string{"alpha"}); err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Errorf("expected guiCmd(alpha) to fail because alpha is disabled, got %v", err)
		}
	}

	// Disable beta too, then run -a must fail with no active enabled profiles
	if err := disableCmd.RunE(disableCmd, []string{"beta"}); err != nil {
		t.Fatalf("disableCmd(beta) failed: %v", err)
	}
	prevRunAll := runAll
	runAll = true
	t.Cleanup(func() { runAll = prevRunAll })
	if err := runCmd.RunE(runCmd, nil); err == nil || !strings.Contains(err.Error(), "no active enabled profiles") {
		t.Errorf("expected runCmd -a with all profiles disabled to return error, got %v", err)
	}

	// Re-enable both via enableCmd
	if err := enableCmd.RunE(enableCmd, []string{"alpha", "beta"}); err != nil {
		t.Fatalf("enableCmd failed: %v", err)
	}
	if profile.IsDisabled("alpha") || profile.IsDisabled("beta") {
		t.Errorf("expected both alpha and beta to be enabled")
	}
}
