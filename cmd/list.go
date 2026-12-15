package cmd

import (
	"context"
	"fmt"
	"io"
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

type profileListRow struct {
	Name   string
	Status string
	Tier   string
	Prio   int
	Email  string
	Config string
}

func resolveProfileListRows(ctx context.Context, profiles []string, currentProfile string, priorities map[string]int, disabledMap map[string]bool, duplicates map[string][]string) []profileListRow {
	rows := make([]profileListRow, len(profiles))
	type fetchTarget struct {
		index     int
		name      string
		needTier  bool
		needEmail bool
	}
	var toFetch []fetchTarget

	for i, p := range profiles {
		isDisabled := disabledMap[p]
		status := "active"
		if isDisabled {
			status = "disabled"
		} else if p == currentProfile {
			status = "active (default)"
		}

		var tier string
		var tierOK bool
		if isDisabled {
			tier, tierOK = profile.GetCachedTier(p, 0)
		} else {
			tier, tierOK = profile.GetCachedTier(p, profile.TierCacheTTL)
		}

		email, emailErr := profile.GetCachedEmail(p)
		emailOK := emailErr == nil && email != ""

		if !isDisabled && profile.HasProfileToken(p) && (!tierOK || tier == "" || !emailOK) {
			toFetch = append(toFetch, fetchTarget{
				index:     i,
				name:      p,
				needTier:  !tierOK || tier == "",
				needEmail: !emailOK,
			})
		}

		rows[i] = profileListRow{
			Name:   p,
			Status: status,
			Tier:   tier,
			Prio:   priorities[p],
			Email:  email,
			Config: profile.GetConfigSummary(p),
		}
	}

	if len(toFetch) > 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		maxWorkers := 6
		if maxWorkers > len(toFetch) {
			maxWorkers = len(toFetch)
		}
		semaphore := make(chan struct{}, maxWorkers)
		var wg sync.WaitGroup

		for _, target := range toFetch {
			wg.Add(1)
			go func(t fetchTarget) {
				defer wg.Done()
				semaphore <- struct{}{}
				defer func() { <-semaphore }()

				if t.needTier {
					if fetchedTier, err := profile.FetchProfileTier(fetchCtx, t.name); err == nil && fetchedTier != "" {
						rows[t.index].Tier = fetchedTier
					}
				}
				if t.needEmail {
					if fetchedEmail, err := profile.FetchProfileEmail(fetchCtx, t.name); err == nil && fetchedEmail != "" {
						rows[t.index].Email = fetchedEmail
					}
				}
			}(target)
		}
		wg.Wait()
	}

	for i, p := range profiles {
		if rows[i].Tier == "" {
			rows[i].Tier = "-"
		}
		if rows[i].Email == "" {
			rows[i].Email = "-"
		}
		if dupList, isDup := duplicates[p]; isDup {
			rows[i].Email += fmt.Sprintf(" [!] DUPLICATE TOKEN (shared with %v)", dupList)
		}
	}

	return rows
}

func renderProfileListTable(w io.Writer, rows []profileListRow) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROFILE\tSTATUS\tTIER\tPRIO\tEMAIL\tCONFIG")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", r.Name, r.Status, r.Tier, r.Prio, r.Email, r.Config)
	}
	tw.Flush()
}

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List all configured profiles and their status",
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
			rows := resolveProfileListRows(cmd.Context(), profiles, currentProfile, priorities, disabledMap, duplicates)
			fmt.Println("Profiles:")
			renderProfileListTable(os.Stdout, rows)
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

				results[index] = profile.CollectProfileQuotaInfoFresh(ctx, name, true)
			}(i, pName)
		}

		wg.Wait()

		fmt.Println("Profiles & Quota Status:")
		profile.RenderQuotaTable(os.Stdout, results, currentProfile, priorities)
		return nil
	},
}

func init() {
	listCmd.Flags().BoolVarP(&listQuota, "quota", "q", false, "Show quota summary for each profile")
	rootCmd.AddCommand(listCmd)
}
