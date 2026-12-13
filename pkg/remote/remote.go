package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/quaywin/agys/pkg/fsutil"
	"github.com/quaywin/agys/pkg/mcp"
	"github.com/quaywin/agys/pkg/profile"
)

const (
	daemonInfoFilename = "remote_daemon.json"
	daemonLogFilename  = "remote.log"
)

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
	exists, profileDir, err := profile.Exists(profileName)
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

	if !profile.IsProcessAlive(info.PID) {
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
	return fsutil.WriteFileAtomic(GetDaemonInfoPath(profileDir), data, 0600)
}

// RemoveRemoteDaemonInfo removes the daemon metadata file.
func RemoveRemoteDaemonInfo(profileDir string) error {
	return os.Remove(GetDaemonInfoPath(profileDir))
}

// ListRunningRemoteDaemons returns a sorted list of all active remote daemons across all profiles.
func ListRunningRemoteDaemons() ([]RemoteDaemonInfo, error) {
	profiles, err := profile.List()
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
		_ = proc.Signal(syscall.SIGTERM)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !profile.IsProcessAlive(info.PID) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}

		if profile.IsProcessAlive(info.PID) {
			_ = proc.Kill()
			time.Sleep(100 * time.Millisecond)
		}
	}

	profileDir, _ := profile.GetProfileDir(profileName)
	_ = RemoveRemoteDaemonInfo(profileDir)

	return info, nil
}

// StartRemoteDaemon initializes profile environment and launches the remote daemon.
func StartRemoteDaemon(ctx context.Context, profileName string, instanceName string, skipPermissions bool, foreground bool, extraArgs []string) (*RemoteDaemonInfo, error) {
	var targetProfile string
	if profile.IsAuto(profileName) {
		best, err := profile.SelectBestProfileDetailed(ctx)
		if err != nil {
			return nil, fmt.Errorf("auto profile selection failed: %w", err)
		}
		targetProfile = best.ProfileName
		if msg := profile.FormatAutoSelectedMessage("profile", best); msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
	} else {
		exists, _, err := profile.Exists(profileName)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("profile %q does not exist", profileName)
		}
		if profile.IsDisabled(profileName) {
			return nil, profile.DisabledProfileError(profileName)
		}
		targetProfile = profileName
	}

	profileDir, err := profile.GetProfileDir(targetProfile)
	if err != nil {
		return nil, err
	}

	existingInfo, isRunning, _ := GetRemoteDaemonInfo(targetProfile)
	if isRunning && existingInfo != nil {
		if existingInfo.Port > 0 {
			return existingInfo, fmt.Errorf("remote daemon for profile %q is already running (PID: %d, Port: %d). Stop it first with `agys remote stop %s` or use --force", targetProfile, existingInfo.PID, existingInfo.Port, targetProfile)
		}
		return existingInfo, fmt.Errorf("remote daemon for profile %q is already running (PID: %d). Stop it first with `agys remote stop %s` or use --force", targetProfile, existingInfo.PID, targetProfile)
	}

	_ = profile.SyncAllTokenLocations(profileDir)
	_ = profile.EnsureOnboardingCompleted(profileDir)
	_ = profile.EnsureKeychain(profileDir)
	profile.SyncDiskTokenToKeychain(profileDir)
	_ = profile.SyncTrustedWorkspaces()
	mcp.MergeSharedMcpForLaunch(profileDir)

	finalArgs := []string{"--remote-control"}
	if skipPermissions {
		finalArgs = append(finalArgs, "--dangerously-skip-permissions")
	}
	finalArgs = append(finalArgs, extraArgs...)

	logPath := filepath.Join(profileDir, daemonLogFilename)

	if foreground {
		runErr := profile.RunCmdWithSignals(ctx, profileDir, finalArgs...)
		return &RemoteDaemonInfo{
			Profile:   targetProfile,
			Name:      instanceName,
			StartedAt: time.Now(),
			LogPath:   logPath,
		}, runErr
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open log file %s: %w", logPath, err)
	}

	execCmd := profile.BuildCmd(profileDir, finalArgs...)
	execCmd.Stdout = logFile
	execCmd.Stderr = logFile
	execCmd.Stdin = nil

	profile.SetupDetachedProcess(execCmd)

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
