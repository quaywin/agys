package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var (
	quotaActivateDryRun bool
	quotaActivateForce  bool
	quotaActivateJSON   bool
)

var quotaActivateCmd = &cobra.Command{
	Use:               "activate [profile_name...]",
	Short:             "Activate unactivated (100% weekly quota) profiles with a minimal Gemini prompt",
	Long:              `Checks enabled (or specified) profiles and sends one minimal Gemini prompt (isolated from Herdr/Keychain) to each profile whose weekly quota is still 100% and 5h quota is >= 50%, starting its 7-day weekly reset window.`,
	ValidArgsFunction: CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		targetCount := len(args)
		if targetCount == 0 {
			if enabled, err := profile.ListEnabled(); err == nil {
				targetCount = len(enabled)
			}
		}
		ctx, cancel := context.WithTimeout(commandContext(cmd), profile.ActivationTimeoutForCount(targetCount))
		defer cancel()

		results, err := profile.ActivateUnactivatedProfiles(ctx, profile.ActivateOptions{
			Profiles: args,
			DryRun:   quotaActivateDryRun,
			Force:    quotaActivateForce,
			Fresh:    true,
		})
		if err != nil {
			return err
		}

		if quotaActivateJSON {
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			if encErr := encoder.Encode(results); encErr != nil {
				return encErr
			}
		} else if len(results) == 0 {
			fmt.Println("No enabled profiles found.")
			return nil
		} else {
			if quotaActivateDryRun {
				fmt.Println("Weekly Quota Activation Plan (dry-run):")
			} else {
				fmt.Println("Weekly Quota Activation Results:")
			}
			profile.RenderActivationTable(os.Stdout, results)
		}

		activatedCount, failedCount := summarizeActivationOutcomes(results)
		if !quotaActivateDryRun && failedCount > 0 && activatedCount == 0 {
			return fmt.Errorf("weekly activation failed for %d profile(s)", failedCount)
		}
		return nil
	},
}

func summarizeActivationOutcomes(results []profile.ProfileActivationResult) (activated, failed int) {
	for _, r := range results {
		switch r.Status {
		case profile.ActivationStatusActivated:
			activated++
		case profile.ActivationStatusFailed:
			failed++
		}
	}
	return activated, failed
}

var bgActivateWeeklyCmd = &cobra.Command{
	Use:    "__activate-weekly [exclude_profile]",
	Short:  "Internal: activate other unactivated (100% weekly quota) profiles in the background",
	Hidden: true,
	Args:   cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		targetCount := 0
		if enabled, err := profile.ListEnabled(); err == nil {
			targetCount = len(enabled)
		}
		ctx, cancel := context.WithTimeout(context.Background(), profile.ActivationTimeoutForCount(targetCount))
		defer cancel()

		var exclude []string
		if len(args) > 0 && args[0] != "" {
			exclude = append(exclude, args[0])
		}
		_, _ = profile.ActivateUnactivatedProfiles(ctx, profile.ActivateOptions{
			Exclude: exclude,
			Fresh:   false,
		})
		return nil
	},
}

func init() {
	quotaActivateCmd.Flags().BoolVar(&quotaActivateDryRun, "dry-run", false, "Show which profiles would be activated without sending prompts")
	quotaActivateCmd.Flags().BoolVar(&quotaActivateForce, "force", false, "Bypass the per-profile activation cooldown")
	quotaActivateCmd.Flags().BoolVarP(&quotaActivateJSON, "json", "j", false, "Output results in JSON format")
	quotaCmd.AddCommand(quotaActivateCmd)
	rootCmd.AddCommand(bgActivateWeeklyCmd)
}
