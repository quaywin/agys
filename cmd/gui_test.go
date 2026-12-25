package cmd

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGuiCommandFlags(t *testing.T) {
	if guiCmd.Use != "gui [profile_name]" {
		t.Errorf("Expected guiCmd.Use to be 'gui [profile_name]', got %s", guiCmd.Use)
	}

	flag := guiCmd.Flags().Lookup("force")
	if flag == nil {
		t.Fatalf("Expected 'force' flag to exist on guiCmd")
	}
	if flag.Shorthand != "f" {
		t.Errorf("Expected 'force' flag shorthand to be 'f', got %s", flag.Shorthand)
	}
}

func TestBuildGuiOpenArgs_IncludesSharedCacheEnv(t *testing.T) {
	realHome := t.TempDir()
	profDir := filepath.Join(realHome, ".agys", "profiles", "demo")
	t.Setenv("AGYS_DIR", filepath.Join(realHome, ".agys"))
	t.Setenv("HOMEBREW_CACHE", filepath.Join(profDir, "Library", "Caches", "Homebrew"))
	t.Setenv("RBENV_ROOT", "")
	t.Setenv("NPM_CONFIG_DEVDIR", "")
	t.Setenv("npm_config_devdir", "")

	args := buildGuiOpenArgs(profDir, realHome)
	envMap := make(map[string]string)
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--env" {
			parts := strings.SplitN(args[i+1], "=", 2)
			if len(parts) == 2 {
				envMap[parts[0]] = parts[1]
			}
			i++
		}
	}

	if envMap["HOME"] != profDir {
		t.Errorf("expected HOME=%q, got %q", profDir, envMap["HOME"])
	}
	if envMap["AGYS_REAL_HOME"] != realHome {
		t.Errorf("expected AGYS_REAL_HOME=%q, got %q", realHome, envMap["AGYS_REAL_HOME"])
	}
	if envMap["RBENV_ROOT"] != filepath.Join(realHome, ".rbenv") {
		t.Errorf("expected RBENV_ROOT redirected to real home, got %q", envMap["RBENV_ROOT"])
	}
	if !strings.HasPrefix(envMap["HOMEBREW_CACHE"], realHome) {
		t.Errorf("expected HOMEBREW_CACHE redirected to real home, got %q", envMap["HOMEBREW_CACHE"])
	}
	if envMap["NPM_CONFIG_DEVDIR"] == "" || !strings.HasPrefix(envMap["NPM_CONFIG_DEVDIR"], realHome) {
		t.Errorf("expected NPM_CONFIG_DEVDIR redirected to real home, got %q", envMap["NPM_CONFIG_DEVDIR"])
	}
}
