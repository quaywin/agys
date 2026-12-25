package cmd

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var (
	cleanDryRun            bool
	cleanIncludeToolchains bool
	cleanIncludeScratch    bool
	cleanIncludeHistory    bool
	cleanOlderThan         string
	cleanYes               bool
)

var cleanCmd = &cobra.Command{
	Use:               "clean [profile_name...]",
	Aliases:           []string{"gc", "prune"},
	Short:             "Clean per-profile tool caches, duplicated toolchains, stale scratch/history, and temp files",
	Long: `Remove regenerable tool caches (.cache, .npm, .yarn, .pnpm-store, Library/Caches, ide-data logs/blob_storage, .gemini cache/logs),
orphaned .agys-tmp-* files, stale .session_context_*.json files, and misplaced profile binaries.
OAuth tokens, settings, and saved conversations are preserved unless explicitly opted in.

Use --dry-run to preview what would be removed without deleting anything.
Use --include-toolchains to also remove duplicated toolchains/runtime managers (.rustup, .cargo, go, .local/share/mise, .local/share/uv/{python,tools}, .hex, .mix, .nvm, .volta, .bun, .pyenv, .asdf, .rbenv, .gradle, .pub-cache, .cocoapods, fnm, pnpm) inside profiles.
Use --include-scratch to also remove brain/<id>/scratch directories older than --older-than (defaults to 14d).
Use --include-history to also remove saved conversation and brain directories under .gemini (combine with --older-than 90d to prune only old conversations; prompts for confirmation unless --yes is set).`,
	ValidArgsFunction: CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCleanWithIO(args, cmd.InOrStdin(), cmd.OutOrStdout())
	},
}

func init() {
	cleanCmd.Flags().BoolVarP(&cleanDryRun, "dry-run", "n", false, "Preview files and sizes without deleting anything")
	cleanCmd.Flags().BoolVar(&cleanIncludeToolchains, "include-toolchains", false, "Also remove duplicated toolchains/runtime managers (.rustup, .cargo, go, mise, uv, hex, mix, nvm, rbenv, gradle, etc.) inside profiles")
	cleanCmd.Flags().BoolVar(&cleanIncludeScratch, "include-scratch", false, "Also remove old brain/<id>/scratch directories (defaults to older than 14d unless --older-than is set)")
	cleanCmd.Flags().BoolVar(&cleanIncludeHistory, "include-history", false, "Also remove saved conversation and brain history under .gemini (use --older-than to prune by age)")
	cleanCmd.Flags().StringVar(&cleanOlderThan, "older-than", "", "Age threshold for --include-scratch and --include-history (e.g., 14d, 30d, 90d, 2w, 24h)")
	cleanCmd.Flags().BoolVarP(&cleanYes, "yes", "y", false, "Skip confirmation prompt when using --include-scratch or --include-history")
	rootCmd.AddCommand(cleanCmd)
}

func runCleanWithIO(profiles []string, in io.Reader, out io.Writer) error {
	var olderThan time.Duration
	if strings.TrimSpace(cleanOlderThan) != "" {
		if !cleanIncludeScratch && !cleanIncludeHistory {
			return fmt.Errorf("--older-than requires --include-scratch or --include-history")
		}
		parsed, err := profile.ParseAgeDuration(cleanOlderThan)
		if err != nil {
			return err
		}
		olderThan = parsed
	}

	opts := profile.CleanOptions{
		Profiles:          profiles,
		DryRun:            cleanDryRun,
		IncludeToolchains: cleanIncludeToolchains,
		IncludeScratch:    cleanIncludeScratch,
		IncludeHistory:    cleanIncludeHistory,
		OlderThan:         olderThan,
	}

	var result *profile.CleanResult
	var err error
	if (opts.IncludeHistory || opts.IncludeScratch) && !opts.DryRun && !cleanYes {
		previewOpts := opts
		previewOpts.DryRun = true
		preview, previewErr := profile.CleanProfiles(previewOpts)
		if previewErr != nil {
			return previewErr
		}
		if len(preview.Items) == 0 {
			fmt.Fprintln(out, "Nothing to clean — agys profiles are already tidy.")
			printSharedCleanHint(out, profiles, true)
			return nil
		}
		var historyBytes, scratchBytes int64
		for _, item := range preview.Items {
			switch item.Category {
			case "history":
				historyBytes += item.SizeBytes
			case "scratch":
				scratchBytes += item.SizeBytes
			}
		}
		if historyBytes > 0 || scratchBytes > 0 {
			var parts []string
			if historyBytes > 0 {
				if opts.OlderThan > 0 {
					parts = append(parts, fmt.Sprintf("~%s of conversation/brain history older than %s", profile.FormatBytes(historyBytes), strings.TrimSpace(cleanOlderThan)))
				} else {
					parts = append(parts, fmt.Sprintf("~%s of saved conversation/brain history", profile.FormatBytes(historyBytes)))
				}
			}
			if scratchBytes > 0 {
				ageLabel := strings.TrimSpace(cleanOlderThan)
				if ageLabel == "" {
					ageLabel = "14d"
				}
				parts = append(parts, fmt.Sprintf("~%s of conversation scratch files older than %s", profile.FormatBytes(scratchBytes), ageLabel))
			}
			fmt.Fprintf(out, "This will permanently delete %s (total ~%s across %d item(s)).\n",
				strings.Join(parts, " and "), profile.FormatBytes(preview.TotalBytes), len(preview.Items))
			fmt.Fprint(out, "Continue? [y/N]: ")
			if !confirmPrompt(in) {
				fmt.Fprintln(out, "Aborted.")
				return nil
			}
		}
		// Reuse the preview scan directly instead of walking large directories twice.
		result = profile.ApplyCleanResult(preview)
	} else {
		result, err = profile.CleanProfiles(opts)
		if err != nil {
			return err
		}
	}

	if len(result.Items) == 0 {
		fmt.Fprintln(out, "Nothing to clean — agys profiles are already tidy.")
		printSharedCleanHint(out, profiles, opts.IncludeHistory || opts.IncludeScratch)
		return nil
	}
	printSharedCleanHint(out, profiles, opts.IncludeHistory || opts.IncludeScratch)

	type scopeSummary struct {
		bytes        int64
		cacheBytes   int64
		toolBytes    int64
		scratchBytes int64
		histBytes    int64
		tempCount    int
		sessCount    int
		otherCount   int
		errCount     int
	}

	byScope := make(map[string]*scopeSummary)
	var scopes []string
	for _, item := range result.Items {
		s, ok := byScope[item.Scope]
		if !ok {
			s = &scopeSummary{}
			byScope[item.Scope] = s
			scopes = append(scopes, item.Scope)
		}
		s.bytes += item.SizeBytes
		if item.Err != nil {
			s.errCount++
		}
		switch item.Category {
		case "cache":
			s.cacheBytes += item.SizeBytes
		case "toolchain":
			s.toolBytes += item.SizeBytes
		case "scratch":
			s.scratchBytes += item.SizeBytes
		case "history":
			s.histBytes += item.SizeBytes
		case "temp":
			s.tempCount++
		case "stale-session":
			s.sessCount++
		default:
			s.otherCount++
		}
	}

	sort.Slice(scopes, func(i, j int) bool {
		if byScope[scopes[i]].bytes != byScope[scopes[j]].bytes {
			return byScope[scopes[i]].bytes > byScope[scopes[j]].bytes
		}
		return scopes[i] < scopes[j]
	})

	modeLabel := "Cleaned"
	if result.DryRun {
		modeLabel = "Dry Run (no files deleted)"
	}
	fmt.Fprintf(out, "\n\033[1;36m[agys]\033[0m \033[1;37mCache Cleanup — %s\033[0m\n\n", modeLabel)

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SCOPE\tSIZE\tBREAKDOWN")
	for _, scope := range scopes {
		s := byScope[scope]
		fmt.Fprintf(tw, "%s\t%s\t%s\n", scope, profile.FormatBytes(s.bytes), formatCleanBreakdown(s.cacheBytes, s.toolBytes, s.scratchBytes, s.histBytes, s.tempCount, s.sessCount, s.otherCount, s.errCount))
	}
	_ = tw.Flush()

	fmt.Fprintln(out)
	if result.DryRun {
		fmt.Fprintf(out, "Would remove %d item(s) and free ~%s.\n", len(result.Items), profile.FormatBytes(result.TotalBytes))
		fmt.Fprintln(out, "Run 'agys clean' without --dry-run to apply.")
	} else {
		fmt.Fprintf(out, "Removed %d item(s) and freed ~%s.\n", result.RemovedCount, profile.FormatBytes(result.FreedBytes))
		if result.ErrorCount > 0 {
			fmt.Fprintf(out, "Warning: %d item(s) could not be removed.\n", result.ErrorCount)
			for _, item := range result.Items {
				if item.Err != nil {
					fmt.Fprintf(os.Stderr, "  - %s: %v\n", item.Path, item.Err)
				}
			}
		}
	}
	fmt.Fprintln(out)
	return nil
}

func printSharedCleanHint(out io.Writer, profiles []string, wantsHistoryOrScratch bool) {
	if !wantsHistoryOrScratch || len(profiles) == 0 {
		return
	}
	var shared []string
	for _, p := range profiles {
		if profile.IsProfileUsingSharedHistory(p) {
			shared = append(shared, p)
		}
	}
	if len(shared) > 0 {
		fmt.Fprintf(out, "Note: profile(s) [%s] use shared history — run 'agys clean --include-history' (or --include-scratch) without profile names to clean the shared store.\n",
			strings.Join(shared, ", "))
	}
}

func confirmPrompt(in io.Reader) bool {
	if in == nil {
		return false
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && len(line) == 0 {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

func formatCleanBreakdown(cacheBytes, toolBytes, scratchBytes, histBytes int64, tempCount, sessCount, otherCount, errCount int) string {
	var parts []string
	if cacheBytes > 0 {
		parts = append(parts, "cache "+profile.FormatBytes(cacheBytes))
	}
	if toolBytes > 0 {
		parts = append(parts, "toolchains "+profile.FormatBytes(toolBytes))
	}
	if scratchBytes > 0 {
		parts = append(parts, "scratch "+profile.FormatBytes(scratchBytes))
	}
	if histBytes > 0 {
		parts = append(parts, "history "+profile.FormatBytes(histBytes))
	}
	if tempCount > 0 {
		parts = append(parts, fmt.Sprintf("%d temp", tempCount))
	}
	if sessCount > 0 {
		parts = append(parts, fmt.Sprintf("%d stale sessions", sessCount))
	}
	if otherCount > 0 {
		parts = append(parts, fmt.Sprintf("%d stale binaries", otherCount))
	}
	if errCount > 0 {
		parts = append(parts, fmt.Sprintf("%d errors", errCount))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}
