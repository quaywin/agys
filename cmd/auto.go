package cmd

import (
	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var autoActivate bool

var autoCmd = &cobra.Command{
	Use:   "auto -- [agy_commands]",
	Short: "Execute agy command automatically using profile with the best 5h Gemini quota",
	Long:  `Queries 5-hour Gemini model quota across all active profiles in parallel, picks the profile with the highest remaining quota (prioritizing unactivated 100% weekly profiles), and executes the agy command.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if autoActivate {
			prevCtx := cmd.Context()
			cmd.SetContext(withAutoActivate(commandContext(cmd)))
			defer cmd.SetContext(prevCtx)
		}
		return runWithProfile(cmd, profile.AutoProfileKeyword, args)
	},
}

func init() {
	autoCmd.DisableFlagParsing = false
	autoCmd.Flags().BoolVar(&autoActivate, "activate", false, "Trigger background activation for other unactivated (100% weekly quota) profiles")
	rootCmd.AddCommand(autoCmd)
}
