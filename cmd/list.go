package cmd

import (
	"context"
	"fmt"
	"os"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var (
	listQuota bool
)

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List all active profile directories",
	RunE: func(cmd *cobra.Command, args []string) error {
		profiles, err := profile.List()
		if err != nil {
			return err
		}

		if len(profiles) == 0 {
			baseDir, _ := profile.GetBaseDir()
			fmt.Printf("No profiles found in %s\nUse `agys add <profile_name>` to create one.\n", baseDir)
			return nil
		}

		currentProfile, _ := profile.GetCurrent()
		priorities, _ := profile.GetAllPriorities()
		disabledMap, _ := profile.GetAllDisabled()

		duplicates, _ := profile.DetectDuplicateTokens()

		if !listQuota {
			fmt.Println("Active Profiles:")
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "PROFILE\tTIER\tPRIO\tEMAIL\tCONFIG\tPATH")
			for _, p := range profiles {
				dir, _ := profile.GetProfileDir(p)
				pName := p
				if p == currentProfile {
					pName += " (default)"
				}
				if disabledMap[p] {
					pName += " [disabled]"
				}
				tier, _ := profile.GetCachedTier(p, 0)
				if tier == "" {
					tier = "-"
				}
				prio := priorities[p]
				email, _ := profile.GetCachedEmail(p)
				if email == "" {
					email = "-"
				}
				if dupList, isDup := duplicates[p]; isDup {
					email += fmt.Sprintf(" [!] DUPLICATE TOKEN (shared with %v)", dupList)
				}
				cfg := profile.GetConfigSummary(p)
				fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n", pName, tier, prio, email, cfg, dir)
			}
			tw.Flush()
			return nil
		}

		// Query quotas with bounded concurrency (max 6 workers)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		maxWorkers := 6
		if maxWorkers > len(profiles) {
			maxWorkers = len(profiles)
		}
		semaphore := make(chan struct{}, maxWorkers)

		var wg sync.WaitGroup
		results := make([]profile.ProfileQuotaInfo, len(profiles))

		for i, pName := range profiles {
			wg.Add(1)
			go func(index int, name string) {
				defer wg.Done()
				semaphore <- struct{}{}
				defer func() { <-semaphore }()

				results[index] = profile.CollectProfileQuotaInfo(ctx, name, true)
			}(i, pName)
		}

		wg.Wait()

		fmt.Println("Active Profiles & Quota Status:")
		profile.RenderQuotaTable(os.Stdout, results, currentProfile, priorities)
		return nil
	},
}

func init() {
	listCmd.Flags().BoolVarP(&listQuota, "quota", "q", false, "Show quota summary for each profile")
	rootCmd.AddCommand(listCmd)
}
