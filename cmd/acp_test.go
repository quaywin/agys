package cmd

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestAcpCommandFlags(t *testing.T) {
	if acpCmd.Use != "acp [profile_name] [flags]" {
		t.Errorf("Expected acpCmd.Use to be 'acp [profile_name] [flags]', got %s", acpCmd.Use)
	}
	if !acpCmd.DisableFlagParsing {
		t.Errorf("Expected acpCmd.DisableFlagParsing to be true")
	}
}

func TestAcpCommand_NonExistentProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	err := acpCmd.RunE(acpCmd, []string{"nonexistent-test-profile"})
	if err == nil {
		t.Fatalf("Expected error for non-existent profile, got nil")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("Expected error to mention 'does not exist', got: %v", err)
	}
}

func TestAcpCommand_NoProfilesAutoFallback(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	// With no profiles, attempting auto selection should return an error
	err := acpCmd.RunE(acpCmd, []string{"auto"})
	if err == nil {
		t.Fatalf("Expected error when no profiles exist for auto selection, got nil")
	}
	if !strings.Contains(err.Error(), "no profiles found") && !strings.Contains(err.Error(), "auto profile selection failed") {
		t.Errorf("Expected error to mention no profiles found, got: %v", err)
	}
}

func TestParseAcpFlags(t *testing.T) {
	direct, filtered := parseAcpFlags([]string{"--dangerously-skip-permissions", "--direct", "--sandbox"})
	if !direct {
		t.Errorf("expected direct=true for --direct")
	}
	if len(filtered) != 2 || filtered[0] != "--dangerously-skip-permissions" || filtered[1] != "--sandbox" {
		t.Errorf("unexpected filtered args: %v", filtered)
	}

	direct, filtered = parseAcpFlags([]string{"--no-proxy"})
	if !direct || len(filtered) != 0 {
		t.Errorf("expected direct=true and empty filtered for --no-proxy, got direct=%v filtered=%v", direct, filtered)
	}

	direct, filtered = parseAcpFlags([]string{"--", "--direct"})
	if direct || len(filtered) != 2 || filtered[0] != "--" || filtered[1] != "--direct" {
		t.Errorf("expected -- to stop flag parsing and preserve --direct, got direct=%v filtered=%v", direct, filtered)
	}

	direct, filtered = parseAcpFlags([]string{"--sandbox"})
	if direct || len(filtered) != 1 || filtered[0] != "--sandbox" {
		t.Errorf("expected direct=false for --sandbox, got direct=%v filtered=%v", direct, filtered)
	}
}

func TestResolveAcpInvocation(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := profile.Create("quaywin"); err != nil {
		t.Fatalf("profile.Create(quaywin) failed: %v", err)
	}

	t.Run("explicit profile locks profile while keeping proxy", func(t *testing.T) {
		prof, direct, lockProf, filtered, err := resolveAcpInvocation([]string{"quaywin", "--sandbox"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "quaywin" || direct || !lockProf {
			t.Fatalf("expected prof=quaywin direct=false lockProf=true, got prof=%q direct=%v lockProf=%v", prof, direct, lockProf)
		}
		if len(filtered) != 1 || filtered[0] != "--sandbox" {
			t.Fatalf("unexpected filtered args: %v", filtered)
		}
	})

	t.Run("direct flag before explicit profile enables direct bypass", func(t *testing.T) {
		prof, direct, lockProf, filtered, err := resolveAcpInvocation([]string{"--direct", "quaywin"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "quaywin" || !direct || !lockProf || len(filtered) != 0 {
			t.Fatalf("expected prof=quaywin direct=true lockProf=true filtered=[], got prof=%q direct=%v lockProf=%v filtered=%v", prof, direct, lockProf, filtered)
		}
	})

	t.Run("auto keeps multiplexing proxy unlocked by default", func(t *testing.T) {
		prof, direct, lockProf, filtered, err := resolveAcpInvocation([]string{"AUTO", "--sandbox"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "auto" || direct || lockProf {
			t.Fatalf("expected prof=auto direct=false lockProf=false, got prof=%q direct=%v lockProf=%v", prof, direct, lockProf)
		}
		if len(filtered) != 1 || filtered[0] != "--sandbox" {
			t.Fatalf("unexpected filtered args: %v", filtered)
		}
	})

	t.Run("auto with --direct bypasses proxy", func(t *testing.T) {
		prof, direct, lockProf, filtered, err := resolveAcpInvocation([]string{"auto", "--direct"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "auto" || !direct || lockProf || len(filtered) != 0 {
			t.Fatalf("expected prof=auto direct=true lockProf=false filtered=[], got prof=%q direct=%v lockProf=%v filtered=%v", prof, direct, lockProf, filtered)
		}
	})

	t.Run("no args defaults to auto unlocked when current profile unset", func(t *testing.T) {
		prof, direct, lockProf, _, err := resolveAcpInvocation(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "auto" || direct || lockProf {
			t.Fatalf("expected prof=auto direct=false lockProf=false, got prof=%q direct=%v lockProf=%v", prof, direct, lockProf)
		}
	})

	t.Run("no args with auto current profile keeps proxy unlocked", func(t *testing.T) {
		if err := profile.SetCurrent("auto"); err != nil {
			t.Fatalf("SetCurrent(auto) failed: %v", err)
		}
		prof, direct, lockProf, _, err := resolveAcpInvocation(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "auto" || direct || lockProf {
			t.Fatalf("expected prof=auto direct=false lockProf=false, got prof=%q direct=%v lockProf=%v", prof, direct, lockProf)
		}
	})

	t.Run("no args with explicit current profile locks profile via proxy", func(t *testing.T) {
		if err := profile.SetCurrent("quaywin"); err != nil {
			t.Fatalf("SetCurrent failed: %v", err)
		}
		prof, direct, lockProf, _, err := resolveAcpInvocation(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prof != "quaywin" || direct || !lockProf {
			t.Fatalf("expected prof=quaywin direct=false lockProf=true, got prof=%q direct=%v lockProf=%v", prof, direct, lockProf)
		}
	})

	t.Run("invalid traversal profile name returns validation error", func(t *testing.T) {
		if _, _, _, _, err := resolveAcpInvocation([]string{"../etc"}); err == nil {
			t.Fatalf("expected validation error for ../etc")
		}
	})
}

func TestResolveAcpIdleTimeout(t *testing.T) {
	t.Setenv("AGYS_ACP_IDLE_TIMEOUT", "")
	if got := resolveAcpIdleTimeout(); got != 30*time.Minute {
		t.Fatalf("expected default 30m, got %v", got)
	}

	t.Setenv("AGYS_ACP_IDLE_TIMEOUT", "10m")
	if got := resolveAcpIdleTimeout(); got != 10*time.Minute {
		t.Fatalf("expected 10m, got %v", got)
	}

	for _, off := range []string{"0", "0s", "off", "  OFF  ", "false", "none"} {
		t.Setenv("AGYS_ACP_IDLE_TIMEOUT", off)
		if got := resolveAcpIdleTimeout(); got != 0 {
			t.Fatalf("expected 0 for %q, got %v", off, got)
		}
	}

	for _, invalid := range []string{"invalid-duration", "-5m"} {
		t.Setenv("AGYS_ACP_IDLE_TIMEOUT", invalid)
		if got := resolveAcpIdleTimeout(); got != 30*time.Minute {
			t.Fatalf("expected fallback 30m for %q, got %v", invalid, got)
		}
	}
}
