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

const defaultAcpIdleTimeout = 30 * time.Minute

func resolveAcpIdleTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("AGYS_ACP_IDLE_TIMEOUT"))
	if raw == "" {
		return defaultAcpIdleTimeout
	}
	switch strings.ToLower(raw) {
	case "0", "off", "false", "none":
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		return d
	}
	return defaultAcpIdleTimeout
}

func resolveAcpInvocation(args []string) (profileName string, directMode bool, lockProfile bool, filteredArgs []string, err error) {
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
					return "", false, false, nil, existsErr
				}
				if !exists {
					return "", false, false, nil, fmt.Errorf("profile %q does not exist. Use `agys add %s` to create it", first, first)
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
			return "", false, false, nil, defErr
		}
		if defaultProf == "" {
			profileName = profile.AutoProfileKeyword
		} else {
			profileName = defaultProf
		}
	}

	// Explicit profiles lock the proxy to that single profile so client
	// configOptions persistence cannot override or switch away from it,
	// while still retaining cached initialize, disk session/list, and idle hibernation.
	lockProfile = !profile.IsAuto(profileName)

	return profileName, directMode, lockProfile, filteredArgs, nil
}

var acpCmd = &cobra.Command{
	Use:                "acp [profile_name] [flags]",
	Short:              "Start the Agent Client Protocol (ACP) server with profile isolation",
	Long:               `Starts the Agent Client Protocol (ACP) stdio JSON-RPC server for integration with IDEs (Zed, JetBrains, Neovim, etc.). Explicit profile invocations (agys acp <profile>) run locked to that profile through the lightweight ACP proxy (with cached initialize, idle hibernation, and no profile switching). Auto mode (agys acp auto) enables dynamic quota selection and the inline Profile + Quota selector. Pass --direct or --no-proxy to bypass the proxy completely.`,
	DisableFlagParsing: true,
	ValidArgsFunction:  CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		profileName, directMode, lockProfile, filteredArgs, err := resolveAcpInvocation(args)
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
				LockProfile:      lockProfile,
				IdleTimeout:      resolveAcpIdleTimeout(),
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
