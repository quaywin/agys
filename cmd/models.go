package cmd

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var refreshModelsFlag bool

var modelsCmd = &cobra.Command{
	Use:   "models",
	Short: "List and auto-detect available AI models from agy",
	Long:  "Query agy models, detect the highest Flash, Hydrogen flagship, and Pro models along with supported reasoning efforts, and display the cached discovery state.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		var dm *profile.DiscoveredModels
		var err error

		out := cmd.OutOrStdout()
		if refreshModelsFlag {
			fmt.Fprintln(out, "Refreshing available models from agy...")
			dm, err = profile.DiscoverLatestModels()
			if err != nil {
				return fmt.Errorf("failed to query models from agy: %w", err)
			}
		} else {
			dm = profile.GetOrRefreshModels()
		}

		if dm == nil {
			return fmt.Errorf("no model metadata available")
		}

		var top []string
		if dm.LatestFlash != "" {
			top = append(top, "flash: "+dm.LatestFlash)
		}
		if dm.LatestHydrogen != "" {
			top = append(top, "flagship: "+dm.LatestHydrogen)
		}
		if dm.LatestPro != "" {
			top = append(top, "pro: "+dm.LatestPro)
		}
		if len(top) > 0 {
			fmt.Fprintf(out, "Models (%s):\n", strings.Join(top, " · "))
		} else {
			fmt.Fprintln(out, "Models:")
		}

		if len(dm.AllModels) > 0 {
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			for _, m := range dm.AllModels {
				var tags []string
				if m == dm.LatestFlash {
					tags = append(tags, "flash/default")
				}
				if m == dm.LatestHydrogen && dm.LatestHydrogen != "" {
					tags = append(tags, "flagship")
				}
				if m == dm.LatestPro && dm.LatestPro != "" {
					tags = append(tags, "pro")
				}

				effortsStr := ""
				if efforts := dm.ModelEfforts[m]; len(efforts) > 0 {
					effortsStr = "[" + strings.Join(efforts, ", ") + "]"
				}
				tagStr := ""
				if len(tags) > 0 {
					tagStr = "(" + strings.Join(tags, ", ") + ")"
				}

				fmt.Fprintf(tw, "  ● %s\t%s\t%s\n", m, effortsStr, tagStr)
			}
			_ = tw.Flush()
		}

		fmt.Fprintf(cmd.ErrOrStderr(), "Updated %s · refresh: agys models -r\n", dm.FetchedAt.Format("2006-01-02 15:04"))
		return nil
	},
}

func init() {
	modelsCmd.Flags().BoolVarP(&refreshModelsFlag, "refresh", "r", false, "Force an immediate refresh by querying agy models")
	rootCmd.AddCommand(modelsCmd)
}
