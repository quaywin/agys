package profile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDisableAndEnableProfiles(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := Create("work"); err != nil {
		t.Fatalf("Create(work) failed: %v", err)
	}
	if _, err := Create("personal"); err != nil {
		t.Fatalf("Create(personal) failed: %v", err)
	}

	if IsDisabled("work") {
		t.Fatalf("expected newly created profile to be enabled")
	}

	if err := SetDisabled("auto", true); err == nil {
		t.Errorf("expected error when disabling reserved keyword 'auto'")
	}
	if err := SetDisabled("missing", true); err == nil {
		t.Errorf("expected error when disabling non-existent profile")
	}

	// Set work as current default, then disable it -> current must be cleared
	if err := SetCurrent("work"); err != nil {
		t.Fatalf("SetCurrent(work) failed: %v", err)
	}
	if err := SetDisabled("work", true); err != nil {
		t.Fatalf("SetDisabled(work, true) failed: %v", err)
	}
	if !IsDisabled("work") {
		t.Errorf("expected work to be disabled")
	}
	if curr, err := GetCurrent(); err != nil || curr != "" {
		t.Errorf("expected current default to be cleared when disabled, got %q (err=%v)", curr, err)
	}
	if err := SetCurrent("work"); err == nil {
		t.Errorf("expected SetCurrent(work) to fail while work is disabled")
	}

	// ListEnabled excludes disabled profile while List keeps all
	enabled, err := ListEnabled()
	if err != nil {
		t.Fatalf("ListEnabled failed: %v", err)
	}
	if len(enabled) != 1 || enabled[0] != "personal" {
		t.Errorf("expected ListEnabled = [personal], got %v", enabled)
	}

	// Rename migrates disabled state
	if err := Rename("work", "work2"); err != nil {
		t.Fatalf("Rename(work, work2) failed: %v", err)
	}
	if IsDisabled("work") {
		t.Errorf("expected old profile name 'work' to no longer be marked disabled")
	}
	if !IsDisabled("work2") {
		t.Errorf("expected renamed profile 'work2' to remain disabled")
	}

	// Re-enable works
	if err := SetDisabled("work2", false); err != nil {
		t.Fatalf("SetDisabled(work2, false) failed: %v", err)
	}
	if IsDisabled("work2") {
		t.Errorf("expected work2 to be enabled after SetDisabled(false)")
	}

	// Delete cleans up disabled state so recreating same name starts enabled
	if err := SetDisabled("work2", true); err != nil {
		t.Fatalf("SetDisabled(work2, true) failed: %v", err)
	}
	if err := Delete("work2"); err != nil {
		t.Fatalf("Delete(work2) failed: %v", err)
	}
	if _, err := Create("work2"); err != nil {
		t.Fatalf("re-Create(work2) failed: %v", err)
	}
	if IsDisabled("work2") {
		t.Errorf("expected recreated profile 'work2' to start enabled")
	}
}

func TestSelectBestProfile_SkipsDisabledProfiles(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := Create("alpha"); err != nil {
		t.Fatalf("Create(alpha) failed: %v", err)
	}
	if _, err := Create("beta"); err != nil {
		t.Fatalf("Create(beta) failed: %v", err)
	}

	// Disable both profiles -> even with a filterFn fallback, auto-selection must fail cleanly
	if err := SetDisabled("alpha", true); err != nil {
		t.Fatalf("SetDisabled(alpha) failed: %v", err)
	}
	if err := SetDisabled("beta", true); err != nil {
		t.Fatalf("SetDisabled(beta) failed: %v", err)
	}

	_, err := SelectBestProfileFilteredDetailed(context.Background(), func(p string) bool {
		return p == "alpha"
	})
	if err == nil || !strings.Contains(err.Error(), "all profiles are disabled") {
		t.Fatalf("expected 'all profiles are disabled' error, got %v", err)
	}
}

func TestRunTokenKeepAlive_StopsWhenDisabled(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := Create("work"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := SetDisabled("work", true); err != nil {
		t.Fatalf("SetDisabled failed: %v", err)
	}
	if err := RunTokenKeepAlive(context.Background(), "work"); err != nil {
		t.Fatalf("expected RunTokenKeepAlive to exit cleanly when disabled, got %v", err)
	}
}

func TestDisabledMap_DoesNotOverwriteCorruptFile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := Create("work"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	disPath, err := GetDisabledFilePath()
	if err != nil {
		t.Fatalf("GetDisabledFilePath failed: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(disPath), 0700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	if err := os.WriteFile(disPath, []byte("{corrupt"), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := SetDisabled("work", true); err == nil {
		t.Fatalf("expected SetDisabled to fail rather than overwrite corrupt disabled.json")
	}
}
