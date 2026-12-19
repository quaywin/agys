package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncProfileSwitchPlugin(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv(SwitchPluginDisabledEnvVar, "")

	alphaDir, err := Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Create("beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := Create("gamma"); err != nil {
		t.Fatal(err)
	}
	if err := SetDisabled("gamma", true); err != nil {
		t.Fatal(err)
	}

	// Ensure user ~/.agents/skills is never touched.
	userSkillFile := filepath.Join(alphaDir, ".agents", "skills", "my-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(userSkillFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userSkillFile, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}

	// Ensure a user-owned CLI skill named profile-custom (without our marker) is never deleted.
	cliSkillsDir := GetProfileSwitchCLISkillsDir(alphaDir)
	customProfileSkill := filepath.Join(cliSkillsDir, "profile-custom", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(customProfileSkill), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customProfileSkill, []byte("---\nname: profile-custom\n---\nuser skill\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Seed a legacy skills/ dir inside the shared plugin dir to verify cleanup.
	pluginDir := GetProfileSwitchPluginDir(alphaDir)
	legacyPluginSkill := filepath.Join(pluginDir, "skills", "profile-beta", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(legacyPluginSkill), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPluginSkill, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := SyncProfileSwitchPlugin(alphaDir, "alpha"); err != nil {
		t.Fatalf("SyncProfileSwitchPlugin failed: %v", err)
	}

	// Shared plugin dir must NOT have skills/ (so GUI App never lists /profile-*).
	if _, err := os.Stat(filepath.Join(pluginDir, "skills")); !os.IsNotExist(err) {
		t.Errorf("expected shared plugin skills/ dir to be removed")
	}

	// Verify plugin.json schema 1.1.0
	manifestData, err := os.ReadFile(filepath.Join(pluginDir, "plugin.json"))
	if err != nil {
		t.Fatalf("plugin.json missing: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatalf("invalid plugin.json: %v", err)
	}
	if manifest["$schema"] != "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json" {
		t.Errorf("unexpected plugin schema: %v", manifest["$schema"])
	}

	// Verify hooks.json has UserPromptSubmit invoking bare "agys"
	hooksData, err := os.ReadFile(filepath.Join(pluginDir, "hooks.json"))
	if err != nil {
		t.Fatalf("hooks.json missing: %v", err)
	}
	var hooks map[string]any
	if err := json.Unmarshal(hooksData, &hooks); err != nil {
		t.Fatalf("invalid hooks.json: %v", err)
	}
	if hooks["$schema"] != "https://agent-plugins.org/schemas/1.1.0/hooks.schema.json" {
		t.Errorf("unexpected hooks schema: %v", hooks["$schema"])
	}
	hooksMap, _ := hooks["hooks"].(map[string]any)
	ups, _ := hooksMap["UserPromptSubmit"].([]any)
	if len(ups) != 1 {
		t.Fatalf("expected 1 UserPromptSubmit handler, got %d", len(ups))
	}
	handler, _ := ups[0].(map[string]any)
	if handler["command"] != "agys" {
		t.Errorf("expected bare executable command 'agys', got %v", handler["command"])
	}

	// Verify CLI-only skills: profile + profile-beta exist; profile-alpha (current) and profile-gamma (disabled) do not.
	if _, err := os.Stat(filepath.Join(cliSkillsDir, "profile", "SKILL.md")); err != nil {
		t.Errorf("expected cli skills/profile/SKILL.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cliSkillsDir, "profile-beta", "SKILL.md")); err != nil {
		t.Errorf("expected cli skills/profile-beta/SKILL.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cliSkillsDir, "profile-alpha")); !os.IsNotExist(err) {
		t.Errorf("did not expect current profile skill profile-alpha")
	}
	if _, err := os.Stat(filepath.Join(cliSkillsDir, "profile-gamma")); !os.IsNotExist(err) {
		t.Errorf("did not expect disabled profile skill profile-gamma")
	}

	// Stale managed skill directory should be cleaned on re-sync.
	staleFile := filepath.Join(cliSkillsDir, "profile-old", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(staleFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleFile, []byte("old "+profileSwitchSkillMarker), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SyncProfileSwitchPlugin(alphaDir, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(staleFile)); !os.IsNotExist(err) {
		t.Errorf("expected stale managed skill dir to be removed")
	}

	// User-owned skill and ~/.agents/skills must remain untouched.
	if got, err := os.ReadFile(customProfileSkill); err != nil || string(got) == "" {
		t.Errorf("user-owned profile-custom skill was unexpectedly removed: %v", err)
	}
	if got, err := os.ReadFile(userSkillFile); err != nil || string(got) != "keep me" {
		t.Errorf("user skill modified or removed: %q, %v", string(got), err)
	}

	// Disabled env removes plugin dir and managed CLI skills, while preserving user-owned profile-custom.
	t.Setenv(SwitchPluginDisabledEnvVar, "1")
	if err := SyncProfileSwitchPlugin(alphaDir, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pluginDir); !os.IsNotExist(err) {
		t.Errorf("expected plugin dir removed when %s=1", SwitchPluginDisabledEnvVar)
	}
	if _, err := os.Stat(filepath.Join(cliSkillsDir, "profile-beta")); !os.IsNotExist(err) {
		t.Errorf("expected managed CLI skill removed when %s=1", SwitchPluginDisabledEnvVar)
	}
	if _, err := os.Stat(customProfileSkill); err != nil {
		t.Errorf("user-owned profile-custom skill should still exist after plugin removal: %v", err)
	}
}
