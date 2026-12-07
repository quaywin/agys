package cmd

import (
	"fmt"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var disableCmd = &cobra.Command{
	Use:               "disable <profile_name>...",
	Short:             "Disable one or more profiles from selection and execution",
	Long:              `Marks profile(s) as disabled so they are excluded from 'auto' quota selection, 'agys run -a', 'agys quota', and direct execution until re-enabled with 'agys enable'.`,
	ValidArgsFunction: CompleteDisableProfileNames,
	Args:              cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		currentBefore, _ := profile.GetCurrentRaw()
		for _, pName := range args {
			wasDisabled := profile.IsDisabled(pName)
			if err := profile.SetDisabled(pName, true); err != nil {
				return err
			}
			if wasDisabled {
				fmt.Printf("Profile %q is already disabled.\n", pName)
			} else {
				fmt.Printf("Profile %q disabled.\n", pName)
				if currentBefore == pName {
					fmt.Printf("  Note: Cleared %q as default profile.\n", pName)
				}
			}
		}
		return nil
	},
}

var enableCmd = &cobra.Command{
	Use:               "enable <profile_name>...",
	Short:             "Re-enable one or more disabled profiles",
	Long:              `Re-enables previously disabled profile(s) so they participate in 'auto' selection and can be executed normally.`,
	ValidArgsFunction: CompleteEnableProfileNames,
	Args:              cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		for _, pName := range args {
			wasDisabled := profile.IsDisabled(pName)
			if err := profile.SetDisabled(pName, false); err != nil {
				return err
			}
			if !wasDisabled {
				fmt.Printf("Profile %q is already enabled.\n", pName)
			} else {
				fmt.Printf("Profile %q enabled.\n", pName)
			}
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(disableCmd)
	rootCmd.AddCommand(enableCmd)
}
