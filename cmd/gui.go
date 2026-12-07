package cmd

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var forceGui bool

var guiCmd = &cobra.Command{
	Use:               "gui [profile_name]",
	Short:             "Launch Antigravity 2.0 Desktop App (GUI) with a specified profile or default active profile",
	Long:              `Launches the Antigravity 2.0 Desktop App GUI with isolated profile settings and environment variables.`,
	ValidArgsFunction: CompleteProfileNames,
	Args:              cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "darwin" {
			return fmt.Errorf("antigravity 2.0 GUI desktop application is currently only supported on macOS. On Linux, use 'agys run' for CLI or 'agys ide' for IDE")
		}

		var profileName string

		if len(args) > 0 {
			profileName = args[0]
		} else {
			current, err := profile.GetCurrent()
			if err != nil {
				return err
			}
			if current == "" {
				return fmt.Errorf("no profile specified and no default profile set. Specify a profile or set one with `agys use <profile_name>`")
			}
			profileName = current
		}

		var targetProfile string
		if profile.IsAuto(profileName) {
			best, err := profile.SelectBestProfileDetailed(cmd.Context())
			if err != nil {
				return fmt.Errorf("auto profile selection failed: %w", err)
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
			exists, _, err := profile.Exists(profileName)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("profile %q does not exist. Use `agys add %s` to create it", profileName, profileName)
			}
			if profile.IsDisabled(profileName) {
				return profile.DisabledProfileError(profileName)
			}
			targetProfile = profileName
		}

		profileDir, err := profile.GetProfileDir(targetProfile)
		if err != nil {
			return err
		}

		// Prompt if Antigravity GUI is currently running and force flag is not set
		if isAntigravityRunning() && !forceGui {
			fmt.Printf("An instance of Antigravity GUI is currently running. Close it and switch to profile %q? [y/N]: ", targetProfile)
			reader := bufio.NewReader(os.Stdin)
			input, err := reader.ReadString('\n')
			if err != nil {
				return fmt.Errorf("failed to read confirmation input: %w", err)
			}
			input = strings.ToLower(strings.TrimSpace(input))
			if input != "y" && input != "yes" {
				fmt.Println("GUI launch canceled.")
				return nil
			}
		}

		// Set as current profile
		_ = profile.SetCurrent(targetProfile)

		// Automatically sync OAuth token to all locations and ensure onboarding state
		_ = profile.SyncAllTokenLocations(profileDir)
		_ = profile.EnsureOnboardingCompleted(profileDir)

		// Sync profile's OAuth token directly into macOS Keychain
		_ = profile.EnsureKeychain(profileDir)
		profile.SyncDiskTokenToKeychain(profileDir)

		// Make sure all existing Antigravity processes are 100% terminated before launching
		terminateAndWaitAntigravity()

		fmt.Printf("Launching Antigravity 2.0 GUI (%s)...\n", targetProfile)

		// Merge shared MCP registry into the profile before the GUI reads it.
		profile.MergeSharedMcpForLaunch(profileDir)

		// Launch Antigravity GUI with isolated HOME environment
		openCmd := exec.Command("open", "-a", "/Applications/Antigravity.app", "--env", "HOME="+profileDir)
		if err := openCmd.Run(); err != nil {
			return fmt.Errorf("failed to launch Antigravity 2.0 GUI: %w", err)
		}

		return nil
	},
}

func isAntigravityRunning() bool {
	err := exec.Command("pgrep", "-f", "Antigravity").Run()
	return err == nil
}

func terminateAndWaitAntigravity() {
	if err := exec.Command("pkill", "-f", "Antigravity").Run(); err != nil {
		return
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := exec.Command("pgrep", "-f", "Antigravity").Run(); err != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if err := exec.Command("pgrep", "-f", "Antigravity").Run(); err == nil {
		_ = exec.Command("pkill", "-9", "-f", "Antigravity").Run()
		time.Sleep(200 * time.Millisecond)
	}

	time.Sleep(200 * time.Millisecond)
}

func init() {
	guiCmd.Flags().BoolVarP(&forceGui, "force", "f", false, "Force close running GUI instance without confirmation prompt")
	rootCmd.AddCommand(guiCmd)
}
