package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/updater"
	"github.com/quaywin/agys/pkg/version"
	"github.com/spf13/cobra"
)

var doctorCmd = &cobra.Command{
	Use:     "doctor",
	Aliases: []string{"health"},
	Short:   "Perform diagnostic health checks on agys, agy CLI, profiles, and Herdr integration",
	Long:    `Inspect system binaries, OAuth credentials, macOS Keychain integrity, model discovery, and Herdr hooks.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDoctor(cmd.Context())
	},
}

func init() {
	rootCmd.AddCommand(doctorCmd)
}

func runDoctor(ctx context.Context) error {
	fmt.Printf("\n\033[1;36m[agys]\033[0m \033[1;37mHealth Check\033[0m\n\n")

	issues := 0
	warnings := 0

	// 1. Binaries (agys + agy)
	fmt.Printf("\033[1;34m● Binaries\033[0m\n")
	fmt.Printf("  \033[1;32m✓\033[0m agys  v%s (%s/%s)\n", updater.CleanVersion(version.Version), runtime.GOOS, runtime.GOARCH)

	agyPath, err := exec.LookPath("agy")
	if err != nil {
		home, _ := profile.GetRealUserHome()
		candidates := []string{
			filepath.Join(home, ".local", "bin", "agy"),
			"/opt/homebrew/bin/agy",
			"/usr/local/bin/agy",
		}
		for _, c := range candidates {
			if _, statErr := os.Stat(c); statErr == nil {
				agyPath = c
				break
			}
		}
	}

	if agyPath == "" {
		fmt.Printf("  \033[1;31m✗\033[0m agy   not found in PATH or ~/.local/bin, /opt/homebrew/bin\n")
		issues++
	} else {
		verCmd := exec.CommandContext(ctx, agyPath, "--version")
		verCmd.Env = profile.SanitizeAgyEnv(os.Environ(), map[string]string{"AGYS_INTERNAL_EXEC": "1"})
		verOut, verErr := verCmd.Output()
		if verErr == nil {
			installedAgyVer := strings.TrimSpace(string(verOut))
			statusNote := agyPath
			rel, relErr := updater.FetchLatestRelease("google-antigravity", "antigravity-cli")
			if relErr == nil && rel != nil {
				latestVer := updater.CleanVersion(rel.TagName)
				cleanInstalled := updater.CleanVersion(installedAgyVer)
				if updater.IsNewer(cleanInstalled, latestVer) {
					fmt.Printf("  \033[1;33m!\033[0m agy   %s (v%s available via 'agy update') · %s\n", installedAgyVer, latestVer, agyPath)
					warnings++
					statusNote = ""
				} else {
					statusNote = "up to date · " + agyPath
				}
			}
			if statusNote != "" {
				fmt.Printf("  \033[1;32m✓\033[0m agy   %s (%s)\n", installedAgyVer, statusNote)
			}
		} else {
			fmt.Printf("  \033[1;33m!\033[0m agy   %s ('agy --version' failed: %v)\n", agyPath, verErr)
			warnings++
		}
	}

	// 2. Multi-Account Profiles Check
	profiles, err := profile.List()
	if err != nil {
		fmt.Printf("\n\033[1;31m✗ Failed to list profiles: %v\033[0m\n", err)
		issues++
	} else {
		_ = profile.SyncAllProfilesGitConfig()
		_ = profile.SyncAllProfilesGlobalSkills()
		currentProf, _ := profile.GetCurrent()
		fmt.Printf("\n\033[1;34m● Profiles (%d)\033[0m\n", len(profiles))

		if len(profiles) == 0 {
			fmt.Printf("  \033[1;33m!\033[0m No profiles found. Run 'agys add <name>'\n")
			warnings++
		} else {
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			for _, p := range profiles {
				warnings += renderDoctorProfileRow(ctx, tw, p, currentProf)
			}
			_ = tw.Flush()
		}
	}

	// 3. Model Discovery Check
	fmt.Printf("\n\033[1;34m● Models\033[0m\n")
	dm := profile.GetOrRefreshModels()
	if dm != nil && (dm.LatestFlash != "" || dm.LatestHydrogen != "" || dm.LatestPro != "") {
		var modelParts []string
		if dm.LatestFlash != "" {
			modelParts = append(modelParts, "flash: "+dm.LatestFlash)
		}
		if dm.LatestHydrogen != "" {
			effSuffix := ""
			if effs := dm.ModelEfforts[dm.LatestHydrogen]; len(effs) > 0 {
				effSuffix = fmt.Sprintf(" [%s]", strings.Join(effs, ", "))
			}
			modelParts = append(modelParts, "flagship: "+dm.LatestHydrogen+effSuffix)
		}
		if dm.LatestPro != "" {
			modelParts = append(modelParts, "pro: "+dm.LatestPro)
		}
		fmt.Printf("  \033[1;32m✓\033[0m %s (%s)\n", strings.Join(modelParts, " · "), dm.FetchedAt.Format("2006-01-02 15:04"))
	} else {
		fmt.Printf("  \033[1;33m!\033[0m Model cache empty — run 'agys models -r'\n")
		warnings++
	}

	// 4. Herdr Integration Check
	profile.CleanStaleHooksInProfiles()
	_ = profile.CleanStaleHerdrAgentDetectionManifest()
	fmt.Printf("\n\033[1;34m● Herdr\033[0m\n")
	if profile.IsInHerdrEnvironment() {
		paneID := os.Getenv("HERDR_PANE_ID")
		sockPath := os.Getenv("HERDR_SOCKET_PATH")
		if sockPath != "" {
			conn, netErr := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
			if netErr == nil {
				_ = conn.Close()
				fmt.Printf("  \033[1;32m✓\033[0m pane %s · socket ok (%s)\n", paneID, sockPath)
			} else {
				fmt.Printf("  \033[1;33m!\033[0m pane %s · socket unreachable (%v)\n", paneID, netErr)
				warnings++
			}
		} else {
			fmt.Printf("  \033[1;32m✓\033[0m pane %s\n", paneID)
		}
	} else {
		fmt.Printf("  - standalone terminal\n")
	}

	// 5. Storage & Cache Health Check
	const doctorCacheWarnThreshold int64 = 1024 * 1024 * 1024 // 1 GiB per profile
	cleanedStale := profile.CleanStaleEphemeralFiles()
	fmt.Printf("\n\033[1;34m● Storage\033[0m\n")
	if cleanedStale > 0 {
		fmt.Printf("  \033[1;32m✓\033[0m cleaned %d stale temp/session file(s)\n", cleanedStale)
	}
	var totalCacheBytes int64
	var bloatedProfiles, toolchainProfiles []string
	for _, p := range profiles {
		if cacheBytes, cacheErr := profile.GetProfileCacheSize(p); cacheErr == nil {
			totalCacheBytes += cacheBytes
			if cacheBytes >= doctorCacheWarnThreshold {
				bloatedProfiles = append(bloatedProfiles, fmt.Sprintf("%s (%s)", p, profile.FormatBytes(cacheBytes)))
			}
		}
		if dirs, toolErr := profile.GetProfileToolchainDirs(p); toolErr == nil && len(dirs) > 0 {
			toolchainProfiles = append(toolchainProfiles, fmt.Sprintf("%s (%s)", p, strings.Join(dirs, ", ")))
		}
	}
	if len(bloatedProfiles) > 0 {
		fmt.Printf("  \033[1;33m!\033[0m cache total %s · large profile(s): %s — run 'agys clean'\n",
			profile.FormatBytes(totalCacheBytes), strings.Join(bloatedProfiles, ", "))
		warnings++
	} else {
		fmt.Printf("  \033[1;32m✓\033[0m profile caches %s (healthy)\n", profile.FormatBytes(totalCacheBytes))
	}
	if len(toolchainProfiles) > 0 {
		fmt.Printf("  \033[1;33m!\033[0m duplicated toolchains in: %s — run 'agys clean --include-toolchains --dry-run'\n",
			strings.Join(toolchainProfiles, ", "))
		warnings++
	}
	if profile.IsSharedHistoryEnabled() {
		statuses, sharedDir, isCustom, sErr := profile.GetAllProfilesStorageStatus(profiles)
		var brokenProfiles, localProfiles []string
		for _, p := range profiles {
			if st, ok := statuses[p]; ok && st != nil {
				if len(st.BrokenLinks) > 0 {
					brokenProfiles = append(brokenProfiles, p)
				} else if len(st.LocalDirs) > 0 {
					localProfiles = append(localProfiles, p)
				}
			}
		}
		if sErr != nil {
			fmt.Printf("  \033[1;33m!\033[0m shared history error: %v\n", sErr)
			warnings++
		} else if len(brokenProfiles) > 0 {
			fmt.Printf("  \033[1;33m!\033[0m broken shared history link(s) in: %s (target: %s)\n",
				strings.Join(brokenProfiles, ", "), sharedDir)
			warnings++
		} else if len(localProfiles) > 0 {
			origin := ""
			if isCustom {
				origin = " [custom]"
			}
			fmt.Printf("  \033[1;33m!\033[0m shared history%s ready · local profile(s) not migrated: %s — run 'agys storage share'\n",
				origin, strings.Join(localProfiles, ", "))
			warnings++
		} else {
			fmt.Printf("  \033[1;32m✓\033[0m shared history (%s)\n", sharedDir)
		}
	}

	// 6. Final Summary
	fmt.Println()
	if issues == 0 && warnings == 0 {
		fmt.Printf("\033[1;32m✓ All checks passed (0 issues, 0 warnings).\033[0m\n\n")
	} else if issues == 0 {
		fmt.Printf("\033[1;33m! Completed: 0 issues, %d warning(s).\033[0m\n\n", warnings)
	} else {
		fmt.Printf("\033[1;31m✗ Found %d issue(s) and %d warning(s).\033[0m\n\n", issues, warnings)
	}

	return nil
}

func renderDoctorProfileRow(ctx context.Context, tw *tabwriter.Writer, p, currentProf string) int {
	pLabel := p
	if p == currentProf {
		pLabel += " (default)"
	}

	if profile.IsDisabled(p) {
		fmt.Fprintf(tw, "  - %s\tdisabled\t\t\t\n", pLabel)
		return 0
	}

	pDir, _ := profile.GetProfileDir(p)
	token, tokenErr := profile.ReadToken(p)
	if tokenErr != nil || token == nil {
		fmt.Fprintf(tw, "  ! %s\tno token\t\t\trun 'agys add %s'\n", pLabel, p)
		return 1
	}

	tierLabel := "-"
	if t, ok := profile.GetCachedTier(p, 0); ok && t != "" {
		tierLabel = t
	}

	tokenStr := "token ok"
	if !token.Token.Expiry.IsZero() {
		rem := time.Until(token.Token.Expiry)
		if rem > 0 {
			tokenStr = "token " + formatRemainingTime(rem)
		} else {
			tokenStr = "auto-refresh"
		}
	}

	quotaStr := "-"
	if summary, ok := profile.GetCachedQuota(p, 24*time.Hour); ok && summary != nil {
		if details, _ := profile.GetProfileFullQuotaDetailsForModel(ctx, p, ""); details != nil {
			quotaStr = formatDoctorCompactQuota(details)
		}
	}

	var links []string
	if runtime.GOOS == "darwin" {
		if info, lErr := os.Lstat(filepath.Join(pDir, "Library", "Keychains")); lErr == nil && (info.Mode()&os.ModeSymlink != 0) {
			links = append(links, "keychain")
		}
	}
	if info, lErr := os.Lstat(filepath.Join(pDir, ".gitconfig")); lErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			links = append(links, "git")
		} else {
			links = append(links, "git(isolated)")
		}
	}
	if info, lErr := os.Lstat(filepath.Join(pDir, ".agents", "skills")); lErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			links = append(links, "skills")
		} else {
			links = append(links, "skills(isolated)")
		}
	}

	var infoParts []string
	if email, _ := profile.GetCachedEmail(p); email != "" {
		infoParts = append(infoParts, email)
	}
	if len(links) > 0 {
		infoParts = append(infoParts, strings.Join(links, ", "))
	}

	fmt.Fprintf(tw, "  ✓ %s\t%s\t%s\t%s\t%s\n",
		pLabel, tierLabel, tokenStr, quotaStr, strings.Join(infoParts, " · "))
	return 0
}

func formatDoctorCompactQuota(details *profile.ModelQuotaDetails) string {
	var parts []string
	if details.Fraction5H >= 0 {
		s := fmt.Sprintf("5h %d%%", int(details.Fraction5H*100+0.5))
		if details.CompactReset5H != "" {
			s += " (" + details.CompactReset5H + ")"
		}
		parts = append(parts, s)
	}
	if details.FractionWeekly >= 0 {
		s := fmt.Sprintf("wk %d%%", int(details.FractionWeekly*100+0.5))
		if details.CompactResetWeekly != "" {
			s += " (" + details.CompactResetWeekly + ")"
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " · ")
}

func formatRemainingTime(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}
