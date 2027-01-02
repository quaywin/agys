package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quaywin/agys/pkg/mcp"
	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/session"
	"github.com/spf13/cobra"
)

var (
	runAll             bool
	runNoStatusLine    bool
	runNoProfileSwitch bool
	activeEphemeralMcp *mcp.McpServerEntry
)

type autoActivateCtxKey struct{}

func withAutoActivate(ctx context.Context) context.Context {
	return context.WithValue(ctx, autoActivateCtxKey{}, true)
}

func hasAutoActivate(ctx context.Context) bool {
	v, _ := ctx.Value(autoActivateCtxKey{}).(bool)
	return v
}

var runCmd = &cobra.Command{
	Use:               "run [profile_name] -- [agy_commands]",
	Short:             "Execute agy command with specified profile, auto quota selection, or default profile",
	ValidArgsFunction: CompleteRunArgs,
	Args:              cobra.MinimumNArgs(0),
	RunE: func(cmd *cobra.Command, args []string) error {
		if runAll {
			profiles, err := profile.ListEnabled()
			if err != nil {
				return err
			}
			if len(profiles) == 0 {
				return fmt.Errorf("no active enabled profiles found")
			}
			agyArgs := args
			var lastErr error
			for i, p := range profiles {
				fmt.Fprintf(os.Stderr, "\n[agys] Executing on profile %q (%d/%d)...\n", p, i+1, len(profiles))
				if err := runWithProfile(cmd, p, agyArgs); err != nil {
					fmt.Fprintf(os.Stderr, "[agys] Profile %q failed: %v\n", p, err)
					lastErr = err
				}
			}
			return lastErr
		}

		var profileName string
		var agyArgs []string

		var firstArg string
		if len(args) > 0 {
			firstArg = args[0]
		}

		if firstArg != "" && profile.IsAuto(firstArg) {
			profileName = profile.AutoProfileKeyword
			agyArgs = args[1:]
		} else if firstArg != "" {
			exists, _, _ := profile.Exists(firstArg)
			if exists {
				profileName = firstArg
				agyArgs = args[1:]
			} else {
				defaultProf, err := resolveDefaultProfile()
				if err != nil {
					return err
				}
				if defaultProf != "" {
					profileName = defaultProf
					agyArgs = args
				} else {
					if profile.ValidateName(firstArg) != nil && strings.HasPrefix(firstArg, "-") {
						return fmt.Errorf("no profile specified and no default profile set. Specify a profile or set one with `agys use <profile_name>`")
					}
					return fmt.Errorf("profile %q does not exist. Use `agys add %s` to create it, or set a default profile with `agys use <profile_name>`", firstArg, firstArg)
				}
			}
		} else {
			defaultProf, err := resolveDefaultProfile()
			if err != nil {
				return err
			}
			if defaultProf != "" {
				profileName = defaultProf
				agyArgs = args
			} else {
				return fmt.Errorf("no profile specified and no default profile set. Specify a profile or set one with `agys use <profile_name>`")
			}
		}

		return runWithProfile(cmd, profileName, agyArgs)
	},
}

func resolveDefaultProfile() (string, error) {
	current, err := profile.GetCurrent()
	if err != nil {
		return "", err
	}
	if current == "" {
		return "", nil
	}
	if profile.IsAuto(current) {
		return profile.AutoProfileKeyword, nil
	}
	currentExists, _, err := profile.Exists(current)
	if err != nil {
		return "", err
	}
	if currentExists {
		return current, nil
	}
	return "", nil
}

func runWithProfile(cmd *cobra.Command, profileName string, agyArgs []string) error {
	return runWithProfileAndDir(cmd, profileName, agyArgs, "")
}

func extractModelAndEffortFlags(args []string) (explicitModel string, hasModel bool, explicitEffort string, hasEffort bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--model" || arg == "-m" {
			hasModel = true
			if i+1 < len(args) {
				explicitModel = args[i+1]
			}
		} else if strings.HasPrefix(arg, "--model=") {
			hasModel = true
			explicitModel = strings.TrimPrefix(arg, "--model=")
		} else if strings.HasPrefix(arg, "-m=") {
			hasModel = true
			explicitModel = strings.TrimPrefix(arg, "-m=")
		} else if arg == "--effort" {
			hasEffort = true
			if i+1 < len(args) {
				explicitEffort = args[i+1]
			}
		} else if strings.HasPrefix(arg, "--effort=") {
			hasEffort = true
			explicitEffort = strings.TrimPrefix(arg, "--effort=")
		}
	}
	return explicitModel, hasModel, explicitEffort, hasEffort
}

func prepareRunModelAndEffortArgs(profileDir string, agyArgs []string) ([]string, string) {
	explicitModel, hasExplicitModel, explicitEffort, hasExplicitEffort := extractModelAndEffortFlags(agyArgs)

	activeModel := profile.ResolveActiveModel(profileDir, explicitModel)
	preparedArgs := EnsureDefaultModelAndEffort(agyArgs)

	if profileDir != "" && (hasExplicitModel || hasExplicitEffort) {
		effectiveModel, _, effectiveEffort, _ := extractModelAndEffortFlags(preparedArgs)
		if effectiveModel == "" {
			effectiveModel = activeModel
		}
		if effectiveEffort == "" {
			if hasExplicitEffort {
				effectiveEffort = strings.ToLower(strings.TrimSpace(explicitEffort))
			} else {
				_, embeddedEff := profile.SplitModelAndEffort(effectiveModel)
				effectiveEffort = embeddedEff
			}
		}

		// Persist .active_model, .active_effort, and settings.json when the user explicitly selects a model or effort.
		settingsTarget := effectiveModel
		if !profile.IsOrchestratorModel(effectiveModel) {
			if formatted := profile.FormatModelWithEffort(effectiveModel, effectiveEffort); formatted != "" {
				settingsTarget = formatted
			}
		}
		_ = profile.WriteFileAtomic(filepath.Join(profileDir, ".active_model"), []byte(settingsTarget), 0600)
		profile.SyncModelToSettings(profileDir, settingsTarget)

		if effectiveEffort != "" {
			_ = profile.WriteFileAtomic(filepath.Join(profileDir, ".active_effort"), []byte(effectiveEffort+"\n"), 0600)
		} else {
			_ = os.Remove(filepath.Join(profileDir, ".active_effort"))
		}
	}

	return preparedArgs, activeModel
}

func filterSwitchPreservedFlags(args []string) []string {
	var preserved []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			// Do not replay positional prompts/arguments after switching profiles.
			break
		}
		if strings.HasPrefix(arg, "--conversation=") || strings.HasPrefix(arg, "--resume=") || strings.HasPrefix(arg, "-r=") ||
			strings.HasPrefix(arg, "--prompt-interactive=") || strings.HasPrefix(arg, "-i=") ||
			strings.HasPrefix(arg, "--model=") || strings.HasPrefix(arg, "-m=") || strings.HasPrefix(arg, "--effort=") {
			continue
		}
		if arg == "--conversation" || arg == "--resume" || arg == "-r" ||
			arg == "--prompt-interactive" || arg == "-i" ||
			arg == "--model" || arg == "-m" || arg == "--effort" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++ // skip value
			}
			continue
		}
		if arg == "-c" || arg == "--continue" {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			preserved = append(preserved, arg)
			if !strings.Contains(arg, "=") && !agyBoolFlags[arg] && i+1 < len(args) {
				i++
				preserved = append(preserved, args[i])
			}
			continue
		}
		// Drop bare positional prompt arguments so switching does not re-send them.
	}
	return preserved
}

func handleProfileSwitchTransition(currentProfile string, req *profile.SwitchRequest, sessionDir, resumeConvID string, runStartTime time.Time, originalUserArgs []string) (string, []string, error) {
	if req == nil {
		return "", nil, fmt.Errorf("missing switch request")
	}
	target := strings.TrimSpace(req.TargetProfile)
	if err := profile.ValidateSwitchTarget(target, currentProfile); err != nil {
		return "", nil, err
	}

	convID := strings.TrimSpace(req.SessionID)
	if convID == "" {
		convID = session.ResolveExitedConversationID(currentProfile, sessionDir, resumeConvID, runStartTime)
	}

	if convID != "" {
		if migErr := session.MigrateConversation(convID, currentProfile, target); migErr != nil {
			if strings.Contains(migErr.Error(), "not found in profile") {
				// First-turn prompt was intercepted before agy persisted the conversation on disk.
				// Switch cleanly to a fresh session on the target profile.
				fmt.Fprintf(os.Stderr, "\n[agys] Switching profile %q -> %q...\n", currentProfile, target)
				convID = ""
			} else {
				return "", nil, fmt.Errorf("failed to migrate conversation %s from %s to %s: %w", convID, currentProfile, target, migErr)
			}
		} else {
			if srcDir, sErr := profile.GetProfileDir(currentProfile); sErr == nil {
				if dstDir, dErr := profile.GetProfileDir(target); dErr == nil {
					profile.MigrateSessionContextForPane(srcDir, dstDir, profile.ResolveSessionContextKey(), convID)
				}
			}
			fmt.Fprintf(os.Stderr, "\n[agys] Switching profile %q -> %q (migrated conversation %s)...\n", currentProfile, target, convID)
		}
	} else {
		fmt.Fprintf(os.Stderr, "\n[agys] Switching profile %q -> %q...\n", currentProfile, target)
	}

	preservedFlags := filterSwitchPreservedFlags(originalUserArgs)
	var nextArgs []string
	if convID != "" {
		nextArgs = append(nextArgs, "--conversation="+convID)
	}
	nextArgs = append(nextArgs, preservedFlags...)
	return target, nextArgs, nil
}

func runWithProfileAndDir(cmd *cobra.Command, profileName string, agyArgs []string, workingDir string) error {
	// Normalize arguments (e.g. login, auth login, version) to canonical agy syntax
	agyArgs = normalizeAgyArgs(agyArgs)

	// Detect if the user is resuming a conversation and handle profile routing or migration
	var resumeErr error
	profileName, agyArgs, resumeErr = resolveResumeProfile(profileName, agyArgs, workingDir)
	if resumeErr != nil {
		return resumeErr
	}

	isSwitched := false
	for {
		switchReq, nextProfile, nextArgs, runErr := runProfileIteration(cmd, profileName, agyArgs, workingDir, isSwitched)
		if switchReq == nil {
			return runErr
		}
		profileName = nextProfile
		agyArgs = nextArgs
		isSwitched = true
	}
}

func runProfileIteration(cmd *cobra.Command, profileName string, agyArgs []string, workingDir string, isSwitched bool) (*profile.SwitchRequest, string, []string, error) {
	targetProfile, err := resolveTargetProfile(cmd.Context(), profileName, resolveProfileOpts{
		autoLabel: "profile",
	})
	if err != nil {
		return nil, "", nil, err
	}

	if !isSwitched && profile.IsAuto(profileName) && (hasAutoActivate(commandContext(cmd)) || profile.ShouldAutoActivate()) {
		profile.ArmWeeklyActivation(targetProfile)
	}

	_ = os.Setenv("AGYS_PROFILE", targetProfile)

	profileDir, expectedRefreshToken, err := prepareProfileLaunch(targetProfile, launchPrepOpts{
		syncTokens:        true,
		ensureOnboarding:  true,
		syncTrust:         !isSwitched,
		mergeSharedMcp:    true,
		armKeepAlive:      true,
		readExpectedToken: true,
	})
	if err != nil {
		return nil, "", nil, err
	}

	if activeEphemeralMcp != nil {
		ep := *activeEphemeralMcp
		if regErr := mcp.RegisterEphemeralMcpServer(profileDir, ep); regErr != nil {
			return nil, "", nil, fmt.Errorf("failed to register session MCP server %q: %w", ep.Name, regErr)
		}
		defer func() {
			_ = mcp.RemoveEphemeralMcpServer(profileDir, ep.Name)
		}()
	}

	// Keep copy of original user args before model/effort injection for flag preservation and session detection
	originalUserArgs := append([]string(nil), agyArgs...)

	// Resolve, apply, and persist active model and reasoning effort
	agyArgs, activeModel := prepareRunModelAndEffortArgs(profileDir, agyArgs)

	isInteractive := isInteractiveSession(originalUserArgs)

	// Clean up stale session context on fresh new interactive session start (not a resume)
	isResume, resumeConvID := extractResumeFlag(originalUserArgs)
	if !isResume && isInteractive {
		_ = profile.ResetSessionContext(profileDir)
	} else if isResume && resumeConvID != "" {
		if existingState, ok := profile.GetSessionContextState(profileDir); ok && existingState != nil {
			if existingState.ConversationID != "" && existingState.ConversationID != resumeConvID {
				_ = profile.ResetSessionContext(profileDir)
			}
		}
	} else if isResume && isInteractive {
		_ = profile.ResetSessionContext(profileDir)
	}

	// Ensure statusLine hook is configured in settings.json to capture real-time context window and render footer telemetry
	if runNoStatusLine || profile.IsStatusLineDisabled() {
		_ = os.Setenv("AGYS_NO_STATUSLINE", "1")
		_ = profile.RemoveStatusLineSettings(profileDir)
	} else {
		_ = profile.SyncStatusLineSettings(profileDir)
	}

	// Sync managed agys-profile-switch plugin (Agent Plugins 1.1.0 UserPromptSubmit hook + /profile-* skills).
	// When disabled for this launch (--no-profile-switch / AGYS_NO_PROFILE_SWITCH=1), simply omit
	// AGYS_SWITCH_FILE so we do not remove the plugin out from under other concurrent panes.
	var switchFile string
	if isInteractive {
		if runNoProfileSwitch || profile.IsProfileSwitchDisabled() {
			_ = os.Setenv(profile.SwitchPluginDisabledEnvVar, "1")
		} else {
			_ = profile.SyncProfileSwitchPlugin(profileDir, targetProfile)
			if sf, sfErr := profile.NewSwitchRequestFilePath(); sfErr == nil {
				switchFile = sf
				defer os.Remove(switchFile)
			}
		}
	}

	// Ensure Herdr integration hook and display metadata are active ONLY in Herdr environment
	// and when Herdr sync is not explicitly disabled (AGYS_NO_HERDR_SYNC=1).
	clearHerdrOnExit := true
	if profile.IsInHerdrEnvironment() && !profile.IsHerdrSyncDisabled() {
		_ = profile.SyncHerdrIntegration(profileDir)
		// Fast initial Herdr sidebar sync without blocking CLI startup.
		// Scope background metadata fetches to this iteration so they cannot overwrite a newer profile after switching.
		herdrCtx, herdrCancel := context.WithCancel(cmd.Context())

		fastQuota, hasFast := profile.GetProfileFullQuotaDetailsFast(targetProfile, activeModel)
		if hasFast && fastQuota != nil {
			_ = profile.ReportHerdrMetadataWithModel(herdrCtx, targetProfile, activeModel, fastQuota)
		} else {
			if isSwitched {
				// Immediately switch the displayed profile/title and clear the old profile's quota tokens.
				_ = profile.ReportHerdrMetadataImmediate(herdrCtx, targetProfile, activeModel)
			}
			// Fetch fresh quota in background without blocking agy launch.
			go func() {
				bgCtx, bgCancel := context.WithTimeout(herdrCtx, 8*time.Second)
				defer bgCancel()
				_ = profile.ReportHerdrMetadataWithModel(bgCtx, targetProfile, activeModel)
			}()
		}

		// Start background watcher for reset timer / periodic refresh if running in Herdr.
		// Keep sidebar metadata intact during a mid-session profile switch so Herdr does not flicker.
		stopWatcher := profile.StartHerdrQuotaWatcher(herdrCtx, targetProfile, activeModel)
		defer func() {
			stopWatcher()
			herdrCancel()
			if clearHerdrOnExit {
				_ = profile.ClearHerdrMetadata(context.Background())
			}
		}()
	}

	runStartTime := time.Now()
	switchReq, runErr := profile.RunCmdWithSwitchSignalsInDir(cmd.Context(), profileDir, workingDir, switchFile, agyArgs...)

	// Persist any token created in macOS Keychain during execution (e.g. login) to profile disk storage
	profile.SyncKeychainTokenToDisk(profileDir, expectedRefreshToken)

	// Capture the conversation ID that was actually active in this run
	sessionDir := workingDir
	if sessionDir == "" {
		sessionDir, _ = os.Getwd()
	}

	if switchReq != nil && isInteractive {
		nextProfile, nextArgs, trErr := handleProfileSwitchTransition(targetProfile, switchReq, sessionDir, resumeConvID, runStartTime, originalUserArgs)
		if trErr != nil {
			return nil, "", nil, trErr
		}
		clearHerdrOnExit = false
		return switchReq, nextProfile, nextArgs, nil
	}

	idAfter := session.ResolveExitedConversationID(targetProfile, sessionDir, resumeConvID, runStartTime)

	if idAfter != "" && isInteractive {
		// Save to cache for O(1) next-time startup
		_ = session.SaveLastConversation(idAfter)

		// Filter out conversation-triggering arguments from original args to preserve other flags
		preservedFlags := filterPreservedSessionFlags(originalUserArgs)

		var extraFlags string
		if len(preservedFlags) > 0 {
			_ = session.SaveSessionFlags(idAfter, preservedFlags)
			var quotedFlags []string
			for _, f := range preservedFlags {
				quotedFlags = append(quotedFlags, shellQuote(f))
			}
			extraFlags = " " + strings.Join(quotedFlags, " ")
		}

		// In interactive terminal (TTY), clear the raw child agy resume lines:
		// "Resume with -c (or command below):"
		// "agy --conversation=..."
		// and replace them with the agys-native command.
		isTTY := false
		if fi, err := os.Stdout.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
			isTTY = true
		}

		sshServer := os.Getenv("AGYS_SSH_SERVER")
		sshPath := os.Getenv("AGYS_SSH_PATH")

		var resumeCmdStr string
		if sshServer != "" {
			pathArg := ""
			if sshPath != "" {
				pathArg = " " + shellQuote(sshPath)
			}
			resumeCmdStr = fmt.Sprintf("agys ssh %s%s %s -- --conversation=%s%s", sshServer, pathArg, targetProfile, idAfter, extraFlags)
		} else {
			resumeCmdStr = fmt.Sprintf("agys run %s -- --conversation=%s%s", targetProfile, idAfter, extraFlags)
		}

		if isTTY {
			// Clear last 2 lines printed by agy and overwrite cleanly with agys command
			fmt.Print("\x1b[1A\x1b[2K\r\x1b[1A\x1b[2K\r")
			fmt.Printf("Resume with 'agys run -c' (or command below):\n%s\n", resumeCmdStr)
		} else {
			fmt.Println(resumeCmdStr)
		}
	}

	return nil, "", nil, runErr
}

func init() {
	runCmd.Flags().BoolVarP(&runAll, "all", "a", false, "Execute agy command across all profiles sequentially")
	runCmd.Flags().BoolVar(&runNoStatusLine, "no-statusline", false, "Disable statusline footer and hook in agy for maximum performance")
	runCmd.Flags().BoolVar(&runNoProfileSwitch, "no-profile-switch", false, "Disable auto-injected /profile-* switcher plugin in agy")
	// Disable flag parsing for arguments after `--` to pass raw flags directly to agy
	runCmd.DisableFlagParsing = false
	rootCmd.AddCommand(runCmd)
}

var agySubcommands = map[string]bool{
	"acp":            true,
	"agent":          true,
	"agents":         true,
	"changelog":      true,
	"conversations":  true,
	"help":           true,
	"install":        true,
	"mcp":            true,
	"mic-serve":      true,
	"models":         true,
	"plugin":         true,
	"plugins":        true,
	"remote-control": true,
	"update":         true,
	"usage":          true,
	"version":        true,
}

var agyBoolFlags = map[string]bool{
	"-c":                               true,
	"--continue":                       true,
	"--dangerously-skip-permissions":   true,
	"--delete-backups":                 true,
	"--disable-slash-commands":         true,
	"--disable-telemetry":              true,
	"--dry-run":                        true,
	"--include-default-customizations": true,
	"--json":                           true,
	"--login":                          true,
	"--new-project":                    true,
	"--no-server":                      true,
	"--process-per-session":            true,
	"--remote-agent":                   true,
	"--remote-control":                 true,
	"--sandbox":                        true,
	"--session":                        true,
	"--skip-aliases":                   true,
	"--skip-path":                      true,
	"--stdio":                          true,
	"--strict":                         true,
	"--undo":                           true,
	"--worker":                         true,
	"-h":                               true,
	"--help":                           true,
	"--version":                        true,
	"-y":                               true,
	"--yes":                            true,
}

var pluginSubcommandVerbs = map[string]bool{
	"list": true, "import": true, "install": true, "uninstall": true,
	"enable": true, "disable": true, "validate": true, "link": true, "help": true,
}

var agySubcommandVerbs = map[string]map[string]bool{
	"conversations":  {"list": true, "clean": true, "compact": true},
	"mcp":            {"list": true, "add": true, "remove": true, "enable": true, "disable": true},
	"plugin":         pluginSubcommandVerbs,
	"plugins":        pluginSubcommandVerbs,
	"remote-control": {"status": true, "start": true, "stop": true},
}

func isAgySubcommand(arg string) bool {
	return agySubcommands[arg]
}

func isAgySubcommandInvocation(args []string, idx int) bool {
	cmd := args[idx]
	if !isAgySubcommand(cmd) {
		return false
	}
	// Subcommand alone with no trailing arguments (e.g. "models", "version", "update")
	if idx == len(args)-1 {
		return true
	}
	// Followed by a flag (e.g. "models -h", "update --check")
	next := args[idx+1]
	if strings.HasPrefix(next, "-") {
		return true
	}
	// Followed by a known subcommand verb (e.g. "auth status", "mcp list")
	if verbs, ok := agySubcommandVerbs[cmd]; ok && verbs[next] {
		return true
	}
	return false
}

func findFirstPositionalIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			// POSIX delimiter: anything after this is user prompt/arguments, not flags or subcommands
			return -1
		}
		if strings.HasPrefix(arg, "-") {
			if strings.Contains(arg, "=") || agyBoolFlags[arg] {
				continue
			}
			i++ // skip flag argument
			continue
		}
		return i
	}
	return -1
}

func isAgySubcommandCall(args []string) bool {
	idx := findFirstPositionalIndex(args)
	if idx < 0 {
		return false
	}
	return isAgySubcommandInvocation(args, idx)
}

func isInteractiveSession(agyArgs []string) bool {
	// First check explicit non-interactive flags
	for _, arg := range agyArgs {
		if arg == "-p" || arg == "--print" || arg == "--prompt" ||
			strings.HasPrefix(arg, "-p=") || strings.HasPrefix(arg, "--prompt=") || strings.HasPrefix(arg, "--print=") ||
			strings.HasPrefix(arg, "--input-format") || strings.HasPrefix(arg, "--output-format") ||
			arg == "-h" || arg == "--help" || arg == "--version" {
			return false
		}
	}

	return !isAgySubcommandCall(agyArgs)
}

// EnsureDefaultModelAndEffort resolves explicit model aliases (auto/latest/flash/hydrogen/pro)
// and normalizes shorthand `-m` flags to `--model` without force-injecting default `--model` or `--effort`,
// allowing modern `agy` versions to select their own server/settings defaults cleanly.
func EnsureDefaultModelAndEffort(args []string) []string {
	// Subcommands do not accept model/effort flags
	if isAgySubcommandCall(args) {
		return args
	}

	finalArgs := make([]string, len(args))
	copy(finalArgs, args)

	for i := 0; i < len(finalArgs); i++ {
		arg := finalArgs[i]
		if arg == "--" {
			break
		}
		if (arg == "-m" || arg == "--model") && i+1 < len(finalArgs) {
			finalArgs[i] = "--model"
			if resolvedAlias := profile.ResolveModelAlias(finalArgs[i+1]); resolvedAlias != "" {
				finalArgs[i+1] = resolvedAlias
			}
			i++
		} else if strings.HasPrefix(arg, "--model=") {
			val := strings.TrimPrefix(arg, "--model=")
			if resolvedAlias := profile.ResolveModelAlias(val); resolvedAlias != "" {
				finalArgs[i] = "--model=" + resolvedAlias
			}
		} else if strings.HasPrefix(arg, "-m=") {
			val := strings.TrimPrefix(arg, "-m=")
			if resolvedAlias := profile.ResolveModelAlias(val); resolvedAlias != "" {
				finalArgs[i] = "--model=" + resolvedAlias
			} else {
				finalArgs[i] = "--model=" + val
			}
		}
	}

	return finalArgs
}

func extractResumeFlag(args []string) (isResume bool, explicitConvID string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--conversation=") {
			return true, strings.TrimPrefix(arg, "--conversation=")
		}
		if strings.HasPrefix(arg, "--resume=") {
			return true, strings.TrimPrefix(arg, "--resume=")
		}
		if strings.HasPrefix(arg, "-r=") {
			return true, strings.TrimPrefix(arg, "-r=")
		}
		if (arg == "--conversation" || arg == "--resume" || arg == "-r") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			return true, args[i+1]
		}
		if arg == "-c" || arg == "--continue" || arg == "-r" || arg == "--resume" {
			return true, ""
		}
	}
	return false, ""
}

func filterPreservedSessionFlags(args []string) []string {
	var preserved []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "--conversation=") || strings.HasPrefix(arg, "--resume=") || strings.HasPrefix(arg, "-r=") {
			continue
		}
		if arg == "--conversation" || arg == "--resume" || arg == "-r" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++ // skip conversation ID
			}
			continue
		}
		if arg == "-c" || arg == "--continue" {
			continue
		}
		preserved = append(preserved, arg)
	}
	return preserved
}

func resolveResumeProfile(profileName string, agyArgs []string, workingDir ...string) (string, []string, error) {
	var detectedProfile string
	var detectedConvID string
	var detectErr error

	isResume, explicitConvID := extractResumeFlag(agyArgs)
	if isResume {
		if explicitConvID != "" {
			detectedConvID = explicitConvID
			if !profile.IsAuto(profileName) && session.ProfileHasConversation(profileName, detectedConvID) {
				detectedProfile = profileName
			} else {
				detectedProfile, detectErr = session.FindProfileByConversation(detectedConvID)
			}
		} else {
			targetDir := ""
			if len(workingDir) > 0 && workingDir[0] != "" {
				targetDir = workingDir[0]
			} else {
				targetDir, _ = os.Getwd()
			}
			detectedProfile, detectedConvID, detectErr = session.FindProfileAndConvByLatestConversationInWorkspace(targetDir)
		}
	}

	if detectErr != nil || detectedProfile == "" {
		return profileName, normalizeResumeArgs(agyArgs, ""), nil
	}

	if profile.IsAuto(profileName) {
		// When conversations live in the shared store, keep "auto" so quota-based selection picks the best enabled profile.
		if profile.IsProfileUsingSharedHistory(detectedProfile) {
			return profileName, normalizeResumeArgs(agyArgs, detectedConvID), nil
		}
		if profile.IsDisabled(detectedProfile) {
			return profileName, agyArgs, fmt.Errorf("resumed conversation %s belongs to disabled profile %q (run `agys enable %s` or specify an enabled profile to migrate)", detectedConvID, detectedProfile, detectedProfile)
		}
		// Auto profile mode: automatically preserve and use the owning profile
		if profileName != detectedProfile {
			fmt.Fprintf(os.Stderr, "[agys] Resumed conversation detected. Auto-switching profile %q -> %q\n", profileName, detectedProfile)
			profileName = detectedProfile
		}
		return profileName, normalizeResumeArgs(agyArgs, detectedConvID), nil
	}

	if profileName != detectedProfile {
		srcDir, _ := profile.GetProfileDir(detectedProfile)
		dstDir, _ := profile.GetProfileDir(profileName)
		sharedBrain := srcDir != "" && dstDir != "" && profile.SameRealPath(
			filepath.Join(srcDir, ".gemini", "antigravity-cli", "brain"),
			filepath.Join(dstDir, ".gemini", "antigravity-cli", "brain"),
		)
		if !sharedBrain {
			// Explicit profile specified, different from detected owner:
			// Migrate the conversation brain to the specified profile so the user can continue with the new profile.
			fmt.Fprintf(os.Stderr, "[agys] Resuming conversation %s on specified profile %q (migrating brain from %q)...\n", detectedConvID, profileName, detectedProfile)
		}
		if err := session.MigrateConversation(detectedConvID, detectedProfile, profileName); err != nil {
			return profileName, agyArgs, fmt.Errorf("failed to migrate conversation %s from %s to %s: %w", detectedConvID, detectedProfile, profileName, err)
		}
	}

	return profileName, normalizeResumeArgs(agyArgs, detectedConvID), nil
}

func normalizeResumeArgs(args []string, convID string) []string {
	normalized := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "--resume=") {
			id := strings.TrimPrefix(arg, "--resume=")
			normalized = append(normalized, "--conversation="+id)
		} else if strings.HasPrefix(arg, "-r=") {
			id := strings.TrimPrefix(arg, "-r=")
			normalized = append(normalized, "--conversation="+id)
		} else if (arg == "--resume" || arg == "-r") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			normalized = append(normalized, "--conversation", args[i+1])
			i++
		} else if arg == "-r" || arg == "--resume" {
			if convID != "" {
				normalized = append(normalized, "--conversation="+convID)
			} else {
				normalized = append(normalized, "--continue")
			}
		} else if arg == "-c" || arg == "--continue" {
			if convID != "" {
				normalized = append(normalized, "--conversation="+convID)
			} else {
				normalized = append(normalized, arg)
			}
		} else {
			normalized = append(normalized, arg)
		}
	}
	return normalized
}

func normalizeAgyArgs(args []string) []string {
	if len(args) == 0 {
		return args
	}

	// 1. Normalize "auth login" or "login" to empty args so agy runs interactively to initiate login
	if (len(args) == 1 && args[0] == "login") ||
		(len(args) == 2 && args[0] == "auth" && args[1] == "login") {
		return []string{}
	}

	// 2. Normalize "version" to "--version" since agy has flag --version instead of subcommand version
	if len(args) == 1 && args[0] == "version" {
		return []string{"--version"}
	}

	return args
}
