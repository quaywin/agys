package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/quaywin/agys/pkg/mcp"
	"github.com/quaywin/agys/pkg/profile"
)

type resolveProfileOpts struct {
	defaultToAuto     bool
	missingCurrentMsg string
	autoLabel         string
	notFoundFmt       string
	filterFn          func(string) bool
	quiet             bool
}

type launchPrepOpts struct {
	syncTokens         bool
	ensureOnboarding   bool
	syncTrust          bool
	mergeSharedMcp     bool
	ensureGitConfig    bool
	ensureGlobalSkills bool
	armKeepAlive       bool
	readExpectedToken  bool
}

func validateEnabledProfile(profileName, notFoundFmt string) error {
	exists, _, err := profile.Exists(profileName)
	if err != nil {
		return err
	}
	if !exists {
		if notFoundFmt == "" {
			notFoundFmt = "profile %q does not exist. Use `agys add %s` to create it"
		}
		return fmt.Errorf(notFoundFmt, profileName, profileName)
	}
	if profile.IsDisabled(profileName) {
		return profile.DisabledProfileError(profileName)
	}
	return nil
}

func logAutoSelectedProfile(label string, best *profile.ProfileScore) {
	if msg := profile.FormatAutoSelectedMessage(label, best); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
	}
}

func resolveTargetProfile(ctx context.Context, requested string, opts resolveProfileOpts) (string, error) {
	profileName := requested
	if profileName == "" {
		current, err := profile.GetCurrent()
		if err != nil {
			return "", err
		}
		if current != "" {
			profileName = current
		} else if opts.defaultToAuto {
			profileName = profile.AutoProfileKeyword
		} else {
			msg := opts.missingCurrentMsg
			if msg == "" {
				msg = "no profile specified and no default profile set. Specify a profile or set one with `agys use <profile_name>`"
			}
			return "", fmt.Errorf("%s", msg)
		}
	}

	if profile.IsAuto(profileName) {
		var best *profile.ProfileScore
		var err error
		if opts.filterFn != nil {
			best, err = profile.SelectBestProfileFilteredDetailed(ctx, opts.filterFn)
		} else {
			best, err = profile.SelectBestProfileDetailed(ctx)
		}
		if err != nil {
			return "", fmt.Errorf("auto profile selection failed: %w", err)
		}
		if !opts.quiet {
			logAutoSelectedProfile(opts.autoLabel, best)
		}
		return best.ProfileName, nil
	}

	if err := validateEnabledProfile(profileName, opts.notFoundFmt); err != nil {
		return "", err
	}
	return profileName, nil
}

func prepareProfileLaunch(profileName string, opts launchPrepOpts) (profileDir string, expectedRefreshToken string, err error) {
	profileDir, err = profile.GetProfileDir(profileName)
	if err != nil {
		return "", "", err
	}

	if opts.syncTokens {
		_ = profile.SyncAllTokenLocations(profileDir)
	}
	if opts.ensureOnboarding {
		_ = profile.EnsureOnboardingCompleted(profileDir)
	}
	if opts.ensureGitConfig {
		_ = profile.EnsureGitConfig(profileDir)
	}
	if opts.ensureGlobalSkills {
		_ = profile.EnsureGlobalSkills(profileDir)
	}
	if opts.readExpectedToken {
		if initTok, readErr := profile.ReadToken(profileName); readErr == nil && initTok != nil {
			expectedRefreshToken = initTok.Token.RefreshToken
		}
	}
	if opts.armKeepAlive {
		profile.ArmTokenKeepAlive(profileName)
	}
	if opts.syncTrust {
		_ = profile.SyncTrustedWorkspaces()
	}
	if opts.mergeSharedMcp {
		mcp.MergeSharedMcpForLaunch(profileDir)
	}

	return profileDir, expectedRefreshToken, nil
}
