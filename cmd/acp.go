package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/quaywin/agys/pkg/acpproxy"
	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

func parseAcpFlags(args []string) (directMode bool, filteredArgs []string) {
	filteredArgs = make([]string, 0, len(args))
	for _, a := range args {
		switch a {
		case "--direct", "--no-proxy":
			directMode = true
		case "--login":
			directMode = true
			filteredArgs = append(filteredArgs, a)
		default:
			filteredArgs = append(filteredArgs, a)
		}
	}
	return directMode, filteredArgs
}

var acpCmd = &cobra.Command{
	Use:                "acp [profile_name] [flags]",
	Short:              "Start the Agent Client Protocol (ACP) server with profile isolation",
	Long:               `Starts the Agent Client Protocol (ACP) stdio JSON-RPC server for integration with IDEs (Zed, JetBrains, Neovim, etc.). Injects a native Profile + Quota selector into ACP configOptions by default (use --direct to bypass the proxy). Supports profile auto-selection (agys acp auto) to dynamically pick the profile with the highest remaining quota.`,
	DisableFlagParsing: true,
	ValidArgsFunction:  CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		var profileName string
		var passThroughArgs []string

		if len(args) > 0 {
			first := args[0]
			if first == "-h" || first == "--help" {
				return cmd.Help()
			}
			if !strings.HasPrefix(first, "-") {
				exists, _, _ := profile.Exists(first)
				if !exists && !profile.IsAuto(first) {
					return fmt.Errorf("profile %q does not exist. Use `agys add %s` to create it", first, first)
				}
				profileName = first
				passThroughArgs = args[1:]
			} else {
				passThroughArgs = args
			}
		}

		directMode, filteredArgs := parseAcpFlags(passThroughArgs)

		if profileName == "" {
			defaultProf, err := resolveDefaultProfile()
			if err != nil {
				return err
			}
			if defaultProf == "" {
				profileName = profile.AutoProfileKeyword
			} else {
				profileName = defaultProf
			}
		}

		baseCtx := cmd.Context()
		if baseCtx == nil {
			baseCtx = context.Background()
		}

		var targetProfile string
		if profile.IsAuto(profileName) {
			best, ok, fastErr := profile.SelectBestProfileFast(4 * time.Hour)
			if fastErr != nil {
				return fmt.Errorf("auto profile selection failed: %w", fastErr)
			}
			if ok && best != nil {
				targetProfile = best.ProfileName
			} else if directMode {
				var err error
				best, err = profile.SelectBestProfileDetailed(baseCtx)
				if err != nil {
					return fmt.Errorf("auto profile selection failed: %w", err)
				}
				targetProfile = best.ProfileName
			}
			if directMode && best != nil && targetProfile != "" {
				scoreStr := fmt.Sprintf("%.1f%%", best.Score*100)
				if best.Score < 0 {
					scoreStr = "N/A"
				}
				var weeklyStr string
				if best.WeeklyScore >= 0 {
					weeklyStr = fmt.Sprintf(", weekly: %.1f%%", best.WeeklyScore*100)
				}
				fmt.Fprintf(os.Stderr, "[agys] Auto-selected ACP profile %q (5h Gemini quota: %s%s)\n", targetProfile, scoreStr, weeklyStr)
			}
		} else {
			if profile.IsDisabled(profileName) {
				return profile.DisabledProfileError(profileName)
			}
			targetProfile = profileName
		}

		if targetProfile != "" {
			_ = os.Setenv("AGYS_PROFILE", targetProfile)
		}

		if !directMode {
			sigCtx, stopSignal := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stopSignal()

			proxy := acpproxy.New(acpproxy.Config{
				InitialSelection: profileName,
				InitialResolved:  targetProfile,
				PassThroughArgs:  filteredArgs,
				Stdin:            os.Stdin,
				Stdout:           os.Stdout,
				Stderr:           os.Stderr,
			})
			return proxy.Run(sigCtx)
		}

		profileDir, err := profile.GetProfileDir(targetProfile)
		if err != nil {
			return err
		}

		// Synchronize tokens across all candidate locations and ensure onboarding state
		_ = profile.SyncAllTokenLocations(profileDir)
		_ = profile.EnsureOnboardingCompleted(profileDir)
		_ = profile.SyncTrustedWorkspaces()
		profile.ArmTokenKeepAlive(targetProfile)

		var expectedRefreshToken string
		if initTok, readErr := profile.ReadToken(targetProfile); readErr == nil && initTok != nil {
			expectedRefreshToken = initTok.Token.RefreshToken
		}

		agyArgs := append([]string{"acp"}, filteredArgs...)
		runErr := profile.RunCmdWithSignalsInDir(baseCtx, profileDir, "", agyArgs...)

		// Persist any token updated or created during execution to profile disk storage
		profile.SyncKeychainTokenToDisk(profileDir, expectedRefreshToken)

		return runErr
	},
}

func init() {
	rootCmd.AddCommand(acpCmd)
}
