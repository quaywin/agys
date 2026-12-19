package cmd

import (
	"os"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var profileSwitchHookCmd = &cobra.Command{
	Use:    "profile-switch-hook",
	Short:  "Internal UserPromptSubmit hook handler for mid-session profile switching",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		profile.SetHookProcess(true)
		return profile.HandleProfileSwitchHook(cmd.Context(), os.Stdin, os.Stdout)
	},
}

func init() {
	rootCmd.AddCommand(profileSwitchHookCmd)
}
