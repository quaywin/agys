package cmd

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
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

		var requested string
		if len(args) > 0 {
			requested = args[0]
		}

		targetProfile, err := resolveTargetProfile(cmd.Context(), requested, resolveProfileOpts{
			autoLabel: "profile",
		})
		if err != nil {
			return err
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

		// Automatically sync OAuth token to all locations, ensure onboarding state, and merge shared MCP
		_, _, _ = prepareProfileLaunch(targetProfile, launchPrepOpts{
			syncTokens:       true,
			ensureOnboarding: true,
			mergeSharedMcp:   true,
		})

		// Sync profile's OAuth token directly into macOS Keychain
		_ = profile.EnsureKeychain(profileDir)
		profile.SyncDiskTokenToKeychain(profileDir)

		// Make sure all existing Antigravity processes are 100% terminated before launching
		terminateAndWaitAntigravity()

		fmt.Printf("Launching Antigravity 2.0 GUI (%s)...\n", targetProfile)

		// Launch Antigravity GUI with isolated HOME and shared host caches/toolchains
		realUserHome, _ := profile.GetRealUserHome()
		openCmd := exec.Command("open", buildGuiOpenArgs(profileDir, realUserHome)...)
		if err := openCmd.Run(); err != nil {
			return fmt.Errorf("failed to launch Antigravity 2.0 GUI: %w", err)
		}

		return nil
	},
}

func buildGuiOpenArgs(profileDir, realUserHome string) []string {
	args := []string{"-a", "/Applications/Antigravity.app", "--env", "HOME=" + profileDir}
	if realUserHome != "" {
		args = append(args, "--env", "AGYS_REAL_HOME="+realUserHome)
	}
	shared := profile.SharedCacheEnv(realUserHome)
	keys := make([]string, 0, len(shared))
	for k := range shared {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--env", k+"="+shared[k])
	}
	return args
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
