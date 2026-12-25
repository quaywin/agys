package cmd

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var (
	storageDryRun bool
	storageForce  bool
)

var storageCmd = &cobra.Command{
	Use:   "storage",
	Short: "Manage shared conversation storage and relocate history to another directory or drive",
	Long: `Inspect, enable/migrate, isolate, or move the shared conversation storage used across profiles.

By default, new profiles symlink UUID-scoped history directories (conversations, brain, annotations,
presence, media_cas) to ~/.agys/shared/antigravity-cli/ while keeping OAuth tokens, settings,
daemon sockets, and conversation_summaries.db isolated per profile.`,
}

var storageStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show shared history configuration, target location, and per-profile link state",
	RunE: func(cmd *cobra.Command, args []string) error {
		enabled := profile.IsSharedHistoryEnabled()
		profiles, err := profile.List()
		if err != nil {
			return err
		}
		sort.Strings(profiles)

		statuses, sharedDir, isCustom, err := profile.GetAllProfilesStorageStatus(profiles)
		if err != nil {
			return err
		}

		mode := "enabled (default)"
		if !enabled {
			mode = "disabled (isolated per profile)"
		}
		origin := "default"
		if isCustom {
			origin = "custom"
		}

		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "\n\033[1;36m[agys]\033[0m \033[1;37mStorage Status\033[0m\n\n")
		fmt.Fprintf(out, "  Shared history : %s\n", mode)
		fmt.Fprintf(out, "  Shared dir     : %s (%s)\n", sharedDir, origin)

		if len(profiles) == 0 {
			fmt.Fprintln(out, "\n  No profiles configured.")
			return nil
		}

		fmt.Fprintln(out)
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PROFILE\tSTATE\tDETAILS")
		for _, p := range profiles {
			st, ok := statuses[p]
			if !ok || st == nil {
				fmt.Fprintf(tw, "%s\terror\tunavailable\n", p)
				continue
			}
			state := "shared"
			var details []string
			if len(st.BrokenLinks) > 0 {
				state = "broken"
				details = append(details, "broken: "+strings.Join(st.BrokenLinks, ", "))
			} else if len(st.LocalDirs) > 0 {
				if st.SharedCount > 0 {
					state = "partial"
				} else {
					state = "local"
				}
				details = append(details, "local: "+strings.Join(st.LocalDirs, ", "))
			}
			if len(st.CustomLinks) > 0 {
				details = append(details, "custom: "+strings.Join(st.CustomLinks, ", "))
			}
			if st.ActiveWarning {
				details = append(details, "active WAL")
			}
			if len(details) == 0 {
				details = append(details, fmt.Sprintf("%d/%d linked", st.SharedCount, len(profile.SharedHistorySubdirs)))
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", p, state, strings.Join(details, " · "))
		}
		_ = tw.Flush()
		fmt.Fprintln(out)
		return nil
	},
}

var storageShareCmd = &cobra.Command{
	Use:   "share [profile_name...]",
	Short: "Enable shared history and migrate existing local profile conversations into the shared store",
	Long: `Merges local conversations, brain, annotations, presence, and media_cas directories from existing
profiles into the shared store (~/.agys/shared/antigravity-cli or custom shared_dir) and replaces
them with symlinks. Collisions keep the newer file; symlinks are left untouched.

Close active agy sessions before migrating, or pass --force to override active WAL checks.`,
	ValidArgsFunction: CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		profiles := args
		if len(profiles) == 0 {
			listed, err := profile.List()
			if err != nil {
				return err
			}
			profiles = listed
		}

		if !storageDryRun {
			cfg, err := profile.LoadStorageConfig()
			if err != nil {
				return err
			}
			enabled := true
			cfg.SharedHistory = &enabled
			if err := profile.SaveStorageConfig(cfg); err != nil {
				return err
			}
		}

		sharedDir, err := profile.GetSharedHistoryDir()
		if err != nil {
			return err
		}
		if storageDryRun {
			fmt.Fprintf(out, "\n\033[1;36m[agys]\033[0m \033[1;37mShare History — Dry Run (no files moved)\033[0m\n")
		} else {
			fmt.Fprintf(out, "\n\033[1;36m[agys]\033[0m \033[1;37mSharing History -> %s\033[0m\n", sharedDir)
		}

		var failed int
		for _, p := range profiles {
			res, err := profile.MigrateProfileToSharedHistory(p, storageDryRun, storageForce)
			if err != nil {
				fmt.Fprintf(out, "  ! %s: %v\n", p, err)
				failed++
				continue
			}
			if len(res.MovedDirs) == 0 {
				fmt.Fprintf(out, "  ✓ %s: already shared\n", p)
				continue
			}
			fmt.Fprintf(out, "  ✓ %s: %s (%d moved, %d merged)\n",
				p, strings.Join(res.MovedDirs, ", "), res.MovedItems, res.MergedItems)
		}
		fmt.Fprintln(out)
		if failed > 0 {
			return fmt.Errorf("%d profile(s) could not be migrated", failed)
		}
		return nil
	},
}

var storageMoveCmd = &cobra.Command{
	Use:   "move <dest_dir>",
	Short: "Move the shared conversation store to another directory or drive (cross-volume safe)",
	Long: `Safely relocates the shared antigravity-cli history directory to <dest_dir> (for example,
/Volumes/QUAYWIN/agys-shared), updates ~/.agys/storage.json, and re-links all profiles.

Uses copy + size/count verification when moving across different filesystems/volumes (EXDEV).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		res, err := profile.MoveSharedHistoryDir(args[0], storageDryRun, storageForce)
		if err != nil {
			return err
		}
		if res.DryRun {
			fmt.Fprintf(out, "Dry run: would move %s -> %s (%d files, %s).\n",
				res.OldDir, res.NewDir, res.FilesMoved, profile.FormatBytes(res.BytesMoved))
			return nil
		}
		fmt.Fprintf(out, "Moved shared history: %s -> %s (%d files, %s).\n",
			res.OldDir, res.NewDir, res.FilesMoved, profile.FormatBytes(res.BytesMoved))
		if res.RelinkedCount > 0 {
			fmt.Fprintf(out, "Updated %d symlink(s) across profile(s): %s\n",
				res.RelinkedCount, strings.Join(res.UpdatedProfiles, ", "))
		}
		return nil
	},
}

var storageIsolateCmd = &cobra.Command{
	Use:   "isolate",
	Short: "Disable shared history for newly created profiles (keeps existing data untouched)",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := profile.LoadStorageConfig()
		if err != nil {
			return err
		}
		disabled := false
		cfg.SharedHistory = &disabled
		if err := profile.SaveStorageConfig(cfg); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Shared history disabled for new profiles (existing symlinks and data were left untouched).")
		return nil
	},
}

func init() {
	storageShareCmd.Flags().BoolVarP(&storageDryRun, "dry-run", "n", false, "Preview migration without moving files")
	storageShareCmd.Flags().BoolVarP(&storageForce, "force", "f", false, "Proceed even if recent conversation WAL files are detected")
	storageMoveCmd.Flags().BoolVarP(&storageDryRun, "dry-run", "n", false, "Preview move without copying or removing files")
	storageMoveCmd.Flags().BoolVarP(&storageForce, "force", "f", false, "Proceed even if recent conversation WAL files are detected")

	storageCmd.AddCommand(storageStatusCmd, storageShareCmd, storageMoveCmd, storageIsolateCmd)
	rootCmd.AddCommand(storageCmd)
}
