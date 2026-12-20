package profile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	profileSwitchPluginName  = "agys-profile-switch"
	profileSwitchSkillMarker = "Handled by agys UserPromptSubmit hook."
)

// GetProfileSwitchPluginDir returns the path to the managed agys-profile-switch plugin inside profileDir.
func GetProfileSwitchPluginDir(profileDir string) string {
	return filepath.Join(profileDir, ".gemini", "config", "plugins", profileSwitchPluginName)
}

// GetProfileSwitchCLISkillsDir returns the CLI-only skills directory inside profileDir.
// Placing /profile and /profile-<name> skills here keeps them out of Antigravity GUI and IDE menus.
func GetProfileSwitchCLISkillsDir(profileDir string) string {
	return filepath.Join(profileDir, ".gemini", "antigravity-cli", "skills")
}

func writeFileIfChanged(path string, content []byte, perm os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return WriteFileAtomic(path, content, perm)
}

func isManagedProfileSwitchSkillDir(dirPath, name string) bool {
	if name != "profile" && !strings.HasPrefix(name, "profile-") {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dirPath, "SKILL.md"))
	if err != nil {
		return false
	}
	return bytes.Contains(data, []byte(profileSwitchSkillMarker))
}

func cleanupManagedCLISkills(cliSkillsDir string, keep map[string]string) {
	entries, err := os.ReadDir(cliSkillsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if keep != nil {
			if _, ok := keep[name]; ok {
				continue
			}
		}
		fullPath := filepath.Join(cliSkillsDir, name)
		if isManagedProfileSwitchSkillDir(fullPath, name) {
			_ = os.RemoveAll(fullPath)
		}
	}
}

// RemoveProfileSwitchPlugin removes the managed agys-profile-switch plugin and its CLI-only skills from profileDir.
func RemoveProfileSwitchPlugin(profileDir string) error {
	if profileDir == "" {
		return nil
	}
	cleanupManagedCLISkills(GetProfileSwitchCLISkillsDir(profileDir), nil)
	return os.RemoveAll(GetProfileSwitchPluginDir(profileDir))
}

// SyncProfileSwitchPlugin writes/updates:
//   - A hooks-only Agent Plugins 1.1.0 plugin inside <profileDir>/.gemini/config/plugins/agys-profile-switch/
//     invoking `agys profile-switch-hook` on UserPromptSubmit (no skills inside the shared plugin dir).
//   - CLI-only skills inside <profileDir>/.gemini/antigravity-cli/skills/:
//     - profile (lists profiles or switches via /profile <name>)
//     - profile-<name> for every enabled profile other than currentProfile
//
// It never touches ~/.agents/skills or user-owned skills.
func SyncProfileSwitchPlugin(profileDir, currentProfile string) error {
	if profileDir == "" {
		return nil
	}
	if IsProfileSwitchDisabled() {
		return RemoveProfileSwitchPlugin(profileDir)
	}

	pluginDir := GetProfileSwitchPluginDir(profileDir)
	if err := os.MkdirAll(pluginDir, 0700); err != nil {
		return err
	}

	// Ensure no skills remain inside the shared plugin directory (would leak into GUI App menus).
	_ = os.RemoveAll(filepath.Join(pluginDir, "skills"))

	manifest := map[string]any{
		"$schema":     "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name":        profileSwitchPluginName,
		"version":     "1.0.0",
		"description": "CLI-only mid-session profile switch hook for agys.",
		"extensions": map[string]any{
			"com.google.antigravity": map[string]any{},
		},
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileIfChanged(filepath.Join(pluginDir, "plugin.json"), append(manifestData, '\n'), 0600); err != nil {
		return err
	}

	hooks := map[string]any{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/hooks.schema.json",
		"hooks": map[string]any{
			"UserPromptSubmit": []map[string]any{
				{
					// Portable hooks 1.1.0 require a bare executable name or ./ plugin-relative path.
					// SanitizeProfilePath ensures standard agys install dirs are on PATH.
					"command": "agys",
					"args":    []string{"profile-switch-hook"},
				},
			},
		},
	}
	hooksData, err := json.MarshalIndent(hooks, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileIfChanged(filepath.Join(pluginDir, "hooks.json"), append(hooksData, '\n'), 0600); err != nil {
		return err
	}

	cliSkillsDir := GetProfileSwitchCLISkillsDir(profileDir)
	if err := os.MkdirAll(cliSkillsDir, 0700); err != nil {
		return err
	}

	desiredSkills := map[string]string{
		"profile": fmt.Sprintf("---\nname: profile\ndescription: List available agys profiles or switch with /profile <name>.\n---\nDo NOT run tools or answer this as a normal prompt. If this message reached the model, tell the user the agys hook did not intercept it (e.g. session just started) and to retry /profile or run !agys switch <name>. %s\n", profileSwitchSkillMarker),
	}

	enabledProfiles, err := ListEnabled()
	if err == nil {
		for _, p := range enabledProfiles {
			if p == currentProfile || ValidateName(p) != nil {
				continue
			}
			skillName := "profile-" + p
			desiredSkills[skillName] = fmt.Sprintf(
				"---\nname: %s\ndescription: Switch agys profile to %s and resume this conversation.\n---\nDo NOT run tools or answer this as a normal prompt. If this message reached the model, tell the user the agys hook did not intercept it (e.g. session just started) and to retry /%s or run !agys switch %s. %s\n",
				skillName, p, skillName, p, profileSwitchSkillMarker,
			)
		}
	}

	for skillName, content := range desiredSkills {
		skillPath := filepath.Join(cliSkillsDir, skillName, "SKILL.md")
		if err := writeFileIfChanged(skillPath, []byte(content), 0600); err != nil {
			return err
		}
	}

	cleanupManagedCLISkills(cliSkillsDir, desiredSkills)
	return nil
}
