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
	for i, a := range args {
		if a == "--" {
			filteredArgs = append(filteredArgs, args[i:]...)
			break
		}
		switch a {
		case "--direct", "--no-proxy":
			directMode = true
		default:
			filteredArgs = append(filteredArgs, a)
		}
	}
	return directMode, filteredArgs
}

func resolveAcpInvocation(args []string) (profileName string, directMode bool, filteredArgs []string, err error) {
	directMode, remaining := parseAcpFlags(args)
	if len(remaining) > 0 {
		first := remaining[0]
		if !strings.HasPrefix(first, "-") {
			if profile.IsAuto(first) {
				profileName = profile.AutoProfileKeyword
				filteredArgs = remaining[1:]
			} else {
				exists, _, existsErr := profile.Exists(first)
				if existsErr != nil {
					return "", false, nil, existsErr
				}
				if !exists {
					return "", false, nil, fmt.Errorf("profile %q does not exist. Use `agys add %s` to create it", first, first)
				}
				profileName = first
				filteredArgs = remaining[1:]
			}
		} else {
			filteredArgs = remaining
		}
	}

	if profileName == "" {
		defaultProf, defErr := resolveDefaultProfile()
		if defErr != nil {
			return "", false, nil, defErr
		}
		if defaultProf == "" {
			profileName = profile.AutoProfileKeyword
		} else {
			profileName = defaultProf
		}
	}

	// Explicit profiles run directly without the multiplexing proxy so client
	// configOptions persistence cannot override or switch the requested profile.
	if !profile.IsAuto(profileName) {
		directMode = true
	}

	return profileName, directMode, filteredArgs, nil
}

var acpCmd = &cobra.Command{
	Use:                "acp [profile_name] [flags]",
	Short:              "Start the Agent Client Protocol (ACP) server with profile isolation",
	Long:               `Starts the Agent Client Protocol (ACP) stdio JSON-RPC server for integration with IDEs (Zed, JetBrains, Neovim, etc.). Explicit profile invocations (agys acp <profile>) run directly locked to that profile. Auto mode (agys acp auto) uses the multiplexing proxy with dynamic quota selection and an inline Profile + Quota selector (use --direct to bypass the proxy).`,
	DisableFlagParsing: true,
	ValidArgsFunction:  CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		profileName, directMode, filteredArgs, err := resolveAcpInvocation(args)
		if err != nil {
			return err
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
				logAutoSelectedProfile("ACP profile", best)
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

		profileDir, expectedRefreshToken, err := prepareProfileLaunch(targetProfile, launchPrepOpts{
			syncTokens:        true,
			ensureOnboarding:  true,
			syncTrust:         true,
			mergeSharedMcp:    true,
			armKeepAlive:      true,
			readExpectedToken: true,
		})
		if err != nil {
			return err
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
