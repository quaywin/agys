package profile

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const daemonInfoFilename = "remote_daemon.json"
const daemonLogFilename = "remote.log"

// RemoteDaemonInfo contains runtime tracking info for a running background remote control daemon.
type RemoteDaemonInfo struct {
	Profile   string    `json:"profile"`
	PID       int       `json:"pid"`
	Port      int       `json:"port"`
	Name      string    `json:"name,omitempty"`
	StartedAt time.Time `json:"started_at"`
	LogPath   string    `json:"log_path"`
}

// GetDaemonInfoPath returns the metadata file path for a profile's remote daemon.
func GetDaemonInfoPath(profileDir string) string {
	return filepath.Join(profileDir, daemonInfoFilename)
}

// GetDaemonLogPath returns the log file path for a profile's remote daemon.
func GetDaemonLogPath(profileDir string) string {
	return filepath.Join(profileDir, daemonLogFilename)
}

// GetRemoteDaemonInfo retrieves the active daemon info for profileName if it is currently running.
// If the process is no longer alive, it cleans up stale metadata and returns false.
func GetRemoteDaemonInfo(profileName string) (*RemoteDaemonInfo, bool, error) {
	exists, profileDir, err := Exists(profileName)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, fmt.Errorf("profile %q does not exist", profileName)
	}

	infoPath := GetDaemonInfoPath(profileDir)
	data, err := os.ReadFile(infoPath)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("failed to read daemon info file: %w", err)
	}

	var info RemoteDaemonInfo
	if err := json.Unmarshal(data, &info); err != nil {
		_ = os.Remove(infoPath)
		return nil, false, nil
	}

	if !isProcessAlive(info.PID) {
		_ = os.Remove(infoPath)
		return nil, false, nil
	}

	return &info, true, nil
}

// SaveRemoteDaemonInfo writes daemon metadata atomically.
func SaveRemoteDaemonInfo(profileDir string, info *RemoteDaemonInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(GetDaemonInfoPath(profileDir), data, 0600)
}

// RemoveRemoteDaemonInfo removes the daemon metadata file.
func RemoveRemoteDaemonInfo(profileDir string) error {
	return os.Remove(GetDaemonInfoPath(profileDir))
}

// ListRunningRemoteDaemons returns a sorted list of all active remote daemons across all profiles.
func ListRunningRemoteDaemons() ([]RemoteDaemonInfo, error) {
	profiles, err := List()
	if err != nil {
		return nil, err
	}

	var running []RemoteDaemonInfo
	for _, p := range profiles {
		info, isRunning, _ := GetRemoteDaemonInfo(p)
		if isRunning && info != nil {
			running = append(running, *info)
		}
	}

	sort.SliceStable(running, func(i, j int) bool {
		return running[i].Profile < running[j].Profile
	})

	return running, nil
}

// StopRemoteDaemon gracefully stops the running remote daemon for profileName.
func StopRemoteDaemon(profileName string) (*RemoteDaemonInfo, error) {
	info, isRunning, err := GetRemoteDaemonInfo(profileName)
	if err != nil {
		return nil, err
	}
	if !isRunning || info == nil {
		return nil, fmt.Errorf("no active remote control daemon running for profile %q", profileName)
	}

	proc, err := os.FindProcess(info.PID)
	if err == nil && proc != nil {
		// Send SIGTERM for graceful termination
		_ = proc.Signal(syscall.SIGTERM)

		// Wait up to 2 seconds for graceful shutdown
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !isProcessAlive(info.PID) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}

		// Force kill if still running
		if isProcessAlive(info.PID) {
			_ = proc.Kill()
			time.Sleep(100 * time.Millisecond)
		}
	}

	profileDir, _ := GetProfileDir(profileName)
	_ = RemoveRemoteDaemonInfo(profileDir)

	return info, nil
}

// StartRemoteDaemon initializes profile environment and launches the remote daemon.
func StartRemoteDaemon(ctx context.Context, profileName string, instanceName string, skipPermissions bool, foreground bool, extraArgs []string) (*RemoteDaemonInfo, error) {
	var targetProfile string
	if IsAuto(profileName) {
		best, err := SelectBestProfileDetailed(ctx)
		if err != nil {
			return nil, fmt.Errorf("auto profile selection failed: %w", err)
		}
		targetProfile = best.ProfileName
		scoreStr := fmt.Sprintf("%.1f%%", best.Score*100)
		if best.Score < 0 {
			scoreStr = "N/A"
		}
		var weeklyStr string
		if best.WeeklyScore >= 0 {
			weeklyStr = fmt.Sprintf(", weekly: %.1f%%", best.WeeklyScore*100)
		}
		fmt.Fprintf(os.Stderr, "[agys] Auto-selected profile %q (5h Gemini quota: %s%s)\n", targetProfile, scoreStr, weeklyStr)
	} else {
		exists, _, err := Exists(profileName)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("profile %q does not exist", profileName)
		}
		if IsDisabled(profileName) {
			return nil, DisabledProfileError(profileName)
		}
		targetProfile = profileName
	}

	profileDir, err := GetProfileDir(targetProfile)
	if err != nil {
		return nil, err
	}

	// Check if already running
	existingInfo, isRunning, _ := GetRemoteDaemonInfo(targetProfile)
	if isRunning && existingInfo != nil {
		if existingInfo.Port > 0 {
			return existingInfo, fmt.Errorf("remote daemon for profile %q is already running (PID: %d, Port: %d). Stop it first with `agys remote stop %s` or use --force", targetProfile, existingInfo.PID, existingInfo.Port, targetProfile)
		}
		return existingInfo, fmt.Errorf("remote daemon for profile %q is already running (PID: %d). Stop it first with `agys remote stop %s` or use --force", targetProfile, existingInfo.PID, targetProfile)
	}

	// Synchronize tokens, onboarding status, and trusted workspaces
	_ = SyncAllTokenLocations(profileDir)
	_ = EnsureOnboardingCompleted(profileDir)
	_ = EnsureKeychain(profileDir)
	SyncDiskTokenToKeychain(profileDir)
	_ = SyncTrustedWorkspaces()

	// Build arguments compatible with modern agy (--remote-control auto-allocates hub port natively;
	// --hub-port and --remote-control-name were removed from agy root CLI).
	finalArgs := []string{"--remote-control"}
	if skipPermissions {
		finalArgs = append(finalArgs, "--dangerously-skip-permissions")
	}
	finalArgs = append(finalArgs, extraArgs...)

	logPath := filepath.Join(profileDir, daemonLogFilename)

	if foreground {
		runErr := RunCmdWithSignals(ctx, profileDir, finalArgs...)
		return &RemoteDaemonInfo{
			Profile:   targetProfile,
			Name:      instanceName,
			StartedAt: time.Now(),
			LogPath:   logPath,
		}, runErr
	}

	// Background detached launch
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open log file %s: %w", logPath, err)
	}

	execCmd := BuildCmd(profileDir, finalArgs...)
	execCmd.Stdout = logFile
	execCmd.Stderr = logFile
	execCmd.Stdin = nil

	setupDetachedProcess(execCmd)

	if err := execCmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("failed to start remote daemon: %w", err)
	}
	_ = logFile.Close()

	info := &RemoteDaemonInfo{
		Profile:   targetProfile,
		PID:       execCmd.Process.Pid,
		Name:      instanceName,
		StartedAt: time.Now(),
		LogPath:   logPath,
	}

	if err := SaveRemoteDaemonInfo(profileDir, info); err != nil {
		_ = execCmd.Process.Kill()
		return nil, fmt.Errorf("failed to save daemon tracking info: %w", err)
	}

	return info, nil
}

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

		// Ensure installation_id exists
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
