package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var ideCmd = &cobra.Command{
	Use:               "ide [profile_name] [project_path]",
	Short:             "Launch Antigravity IDE isolated to a specific profile",
	Long:              `Launches the Antigravity IDE with an isolated profile user-data-dir, allowing multiple independent account sessions.`,
	ValidArgsFunction: CompleteProfileNames,
	Args:              cobra.MaximumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		var profileName string
		var projectPath string

		if len(args) > 0 {
			firstArg := args[0]
			exists, _, _ := profile.Exists(firstArg)
			if exists || profile.IsAuto(firstArg) {
				profileName = firstArg
				if len(args) > 1 {
					projectPath = args[1]
				}
			} else {
				current, err := profile.GetCurrent()
				if err != nil {
					return err
				}
				if current != "" {
					profileName = current
					projectPath = firstArg
				} else {
					return fmt.Errorf("profile %q does not exist and no default profile set. Specify a profile or set one with `agys use <profile_name>`", firstArg)
				}
			}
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

		targetProfile, err := resolveTargetProfile(cmd.Context(), profileName, resolveProfileOpts{
			autoLabel: "IDE profile",
			filterFn:  profile.IsIDEConfigured,
		})
		if err != nil {
			return err
		}

		// Set as current profile
		_ = profile.SetCurrent(targetProfile)

		// Automatically sync OAuth token to all locations and ensure onboarding state
		profileDir, _, err := prepareProfileLaunch(targetProfile, launchPrepOpts{
			syncTokens:         true,
			ensureOnboarding:   true,
			ensureGitConfig:    true,
			ensureGlobalSkills: true,
		})
		if err != nil {
			return err
		}

		ideDataDir := filepath.Join(profileDir, "ide-data")
		_ = os.MkdirAll(ideDataDir, 0755)

		fmt.Printf("Launching Antigravity IDE (%s)...\n", targetProfile)

		if runtime.GOOS == "darwin" {
			openArgs := []string{"-n", "-a", "/Applications/Antigravity IDE.app"}
			if projectPath != "" {
				absPath, err := filepath.Abs(projectPath)
				if err == nil {
					openArgs = append(openArgs, absPath)
				} else {
					openArgs = append(openArgs, projectPath)
				}
			}
			openArgs = append(openArgs, "--args", "--user-data-dir="+ideDataDir)

			openCmd := exec.Command("open", openArgs...)
			if err := openCmd.Run(); err != nil {
				// Fallback to Antigravity.app if Antigravity IDE.app is missing
				openArgs[2] = "/Applications/Antigravity.app"
				openCmd = exec.Command("open", openArgs...)
				if err := openCmd.Run(); err != nil {
					return fmt.Errorf("failed to launch Antigravity IDE: %w", err)
				}
			}
		} else {
			// Linux / Windows / other POSIX: look up executable in PATH
			binNames := []string{"antigravity", "antigravity-ide", "code"}
			var chosenBin string
			for _, bin := range binNames {
				if p, err := exec.LookPath(bin); err == nil && p != "" {
					chosenBin = bin
					break
				}
			}
			if chosenBin == "" {
				return fmt.Errorf("could not find Antigravity IDE binary (searched: %v) in $PATH", binNames)
			}
			ideArgs := []string{"--user-data-dir=" + ideDataDir}
			if projectPath != "" {
				absPath, err := filepath.Abs(projectPath)
				if err == nil {
					ideArgs = append(ideArgs, absPath)
				} else {
					ideArgs = append(ideArgs, projectPath)
				}
			}
			cmd := exec.Command(chosenBin, ideArgs...)
			if err := cmd.Start(); err != nil {
				return fmt.Errorf("failed to start %s: %w", chosenBin, err)
			}
		}

		return nil
	},
}

func init() {
	rootCmd.AddCommand(ideCmd)
}
