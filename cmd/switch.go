package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var switchCmd = &cobra.Command{
	Use:               "switch <profile_name>",
	Short:             "Switch the active agys session to another profile (run inside agy shell mode via !agys switch <profile>)",
	ValidArgsFunction: CompleteProfileNames,
	Args:              cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		target := strings.TrimSpace(args[0])
		switchFile := strings.TrimSpace(os.Getenv(profile.SwitchFileEnvVar))
		if switchFile == "" {
			return fmt.Errorf("no active agys session detected in this shell. Use `agys use %s` to change default profile, `agys run %s -c` to resume on %s, or run `!agys switch %s` inside agy", target, target, target, target)
		}

		currentProfile, _ := profile.ResolveProfileFromEnv()
		if err := profile.ValidateSwitchTarget(target, currentProfile); err != nil {
			return err
		}
		if err := profile.WriteSwitchRequest(switchFile, target, ""); err != nil {
			return err
		}
		cmd.Printf("[agys] Switching session to profile %q...\n", target)
		return nil
	},
}

func init() {
	rootCmd.AddCommand(switchCmd)
}
