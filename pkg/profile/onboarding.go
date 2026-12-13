package profile

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const standardStatePbtxtContent = `post_onboarding: {
  completed_steps: POST_ONBOARDING_STEP_TYPE_MANAGER_WELCOME
  completed_steps: POST_ONBOARDING_STEP_TYPE_USAGE_MODE
  completed_steps: POST_ONBOARDING_STEP_TYPE_AGENT_CONFIGURATION
  completed_steps: POST_ONBOARDING_STEP_TYPE_ADD_WORKSPACE
}
seen_nuxs: {
  uids: 31
  uids: 29
  uids: 27
  uids: 38
  uids: 24
}
agent_onboarding_completed: AGENT_ONBOARDING_STATE_COMPLETED
migrate_convos_into_projects: MIGRATION_STATUS_COMPLETED
`

// EnsureOnboardingCompleted ensures the profile has completed onboarding state,
// preventing web UI from getting stuck on disabled welcome / sign-in wizard buttons.
func EnsureOnboardingCompleted(profileDir string) error {
	stateDirs := []string{
		filepath.Join(profileDir, ".gemini"),
		filepath.Join(profileDir, ".gemini", "antigravity-cli"),
		filepath.Join(profileDir, ".gemini", "antigravity"),
	}

	for _, dir := range stateDirs {
		_ = os.MkdirAll(dir, 0700)

		stateFiles := []string{
			filepath.Join(dir, "antigravity_state.pbtxt"),
			filepath.Join(dir, "jetski_state.pbtxt"),
		}

		for _, stateFile := range stateFiles {
			existingData, err := os.ReadFile(stateFile)
			if err != nil || len(existingData) == 0 {
				_ = WriteFileAtomic(stateFile, []byte(standardStatePbtxtContent), 0600)
			} else if !strings.Contains(string(existingData), "AGENT_ONBOARDING_STATE_COMPLETED") {
				appended := strings.TrimSpace(string(existingData)) + "\nagent_onboarding_completed: AGENT_ONBOARDING_STATE_COMPLETED\n"
				_ = WriteFileAtomic(stateFile, []byte(appended), 0600)
			}
		}

		installIDPath := filepath.Join(dir, "installation_id")
		if _, err := os.Stat(installIDPath); os.IsNotExist(err) {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			uuidStr := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
			_ = WriteFileAtomic(installIDPath, []byte(uuidStr+"\n"), 0600)
		}
	}

	return nil
}
