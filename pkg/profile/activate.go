package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/gofrs/flock"
)

const (
	// WeeklyActivationCooldown prevents repeatedly pinging a profile whose weekly
	// quota still displays 100% right after a minimal prompt due to rounding or API lag.
	WeeklyActivationCooldown = 12 * time.Hour

	// AutoActivateEnvVar opts into background activation of other unactivated (100% weekly)
	// profiles when running `agys auto`.
	AutoActivateEnvVar = "AGYS_AUTO_ACTIVATE"
	// NoAutoActivateEnvVar explicitly disables background weekly activation.
	NoAutoActivateEnvVar = "AGYS_NO_AUTO_ACTIVATE"

	weeklyActivationStateFilename = "weekly_activation.json"
	weeklyActivationLockFilename  = ".activate.lock"
	weeklyActivationPIDFilename   = "activate.pid"
	weeklyActivationPrompt        = "Reply OK"
	weeklyActivationTimeout       = 45 * time.Second
	activateQuotaMaxConcurrency   = 6
)

const (
	ActivationStatusActivated            = "activated"
	ActivationStatusWouldActivate        = "would_activate"
	ActivationStatusAlreadyActive        = "already_active"
	ActivationStatusSkippedLow5H         = "skipped_low_5h"
	ActivationStatusSkippedCooldown      = "skipped_cooldown"
	ActivationStatusSkippedActiveSession = "skipped_active_session"
	ActivationStatusSkippedDisabled      = "skipped_disabled"
	ActivationStatusSkippedNoToken       = "skipped_no_token"
	ActivationStatusFailed               = "failed"
)

var (
	activateFetchQuotaFn      = FetchQuota
	activateFetchQuotaFreshFn = FetchQuotaFresh
	activateRunPromptFn       = runWeeklyActivationPrompt
	activateNowFn             = time.Now
	activateSpawnFn           = spawnWeeklyActivatorProcess
)

// ProfileActivationResult describes the outcome of checking or activating one profile.
type ProfileActivationResult struct {
	ProfileName  string   `json:"profile_name"`
	Status       string   `json:"status"`
	Model        string   `json:"model,omitempty"`
	FiveHBefore  float64  `json:"five_h_before"`
	WeeklyBefore float64  `json:"weekly_before"`
	FiveHAfter   *float64 `json:"five_h_after,omitempty"`
	WeeklyAfter  *float64 `json:"weekly_after,omitempty"`
	Message      string   `json:"message,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// ActivateOptions configures ActivateUnactivatedProfiles.
type ActivateOptions struct {
	Profiles []string      // Explicit profile list; empty scans all enabled profiles.
	Exclude  []string      // Profiles to skip (e.g. active foreground profile in auto mode).
	DryRun   bool          // Report profiles that would be activated without calling agy.
	Force    bool          // Bypass per-profile cooldown checks.
	Cooldown time.Duration // Defaults to WeeklyActivationCooldown when <= 0.
	Fresh    bool          // Bypass fresh quota caches when checking candidates.
}

type weeklyActivationState map[string]time.Time

// ShouldAutoActivate reports whether background weekly activation should trigger during `agys auto`.
// It is opt-in via AGYS_AUTO_ACTIVATE=1 (or the `agys auto --activate` flag) and suppressed in
// hooks, internal executions, CI, or when AGYS_NO_AUTO_ACTIVATE=1 is set.
func ShouldAutoActivate() bool {
	return !isAutoActivateBlocked() && os.Getenv(AutoActivateEnvVar) == "1"
}

// ActivationTimeoutForCount returns a bounded overall timeout scaled to the number
// of candidate profiles so sequential activation does not prematurely time out.
func ActivationTimeoutForCount(count int) time.Duration {
	const minTimeout = 3 * time.Minute
	const maxTimeout = 15 * time.Minute
	if count <= 0 {
		return minTimeout
	}
	scaled := time.Minute + time.Duration(count)*(weeklyActivationTimeout+25*time.Second)
	if scaled < minTimeout {
		return minTimeout
	}
	if scaled > maxTimeout {
		return maxTimeout
	}
	return scaled
}

func isAutoActivateBlocked() bool {
	return os.Getenv(NoAutoActivateEnvVar) == "1" || os.Getenv("AGYS_INTERNAL_EXEC") == "1" || IsHookProcess() || os.Getenv("CI") != ""
}

func weeklyActivationStatePath() (string, error) {
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(agysDir, weeklyActivationStateFilename), nil
}

func readWeeklyActivationState() (weeklyActivationState, error) {
	state := make(weeklyActivationState)
	err := WithFileLock(context.Background(), func() error {
		path, err := weeklyActivationStatePath()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		var loaded weeklyActivationState
		if err := json.Unmarshal(data, &loaded); err == nil && loaded != nil {
			state = loaded
		}
		return nil
	})
	if err != nil {
		return make(weeklyActivationState), err
	}
	return state, nil
}

func recordWeeklyActivation(profileName string, ts time.Time) error {
	return WithFileLock(context.Background(), func() error {
		path, err := weeklyActivationStatePath()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		state := make(weeklyActivationState)
		if data, readErr := os.ReadFile(path); readErr == nil {
			var loaded weeklyActivationState
			if json.Unmarshal(data, &loaded) == nil && loaded != nil {
				state = loaded
			}
		}
		state[profileName] = ts
		encoded, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		return WriteFileAtomic(path, append(encoded, '\n'), 0600)
	})
}

func isWithinCooldown(lastActivated, now time.Time, cooldown time.Duration) bool {
	if lastActivated.IsZero() || cooldown <= 0 {
		return false
	}
	return now.Sub(lastActivated) < cooldown
}

// ResolveActivationModel selects the lightest Gemini model available for activating
// a profile's weekly Gemini quota bucket without consuming Claude/GPT quota.
func ResolveActivationModel() string {
	dm := ReadCachedDiscoveredModels()
	if dm != nil {
		var bestLite string
		var bestLiteVer GeminiModelVersion
		for _, raw := range dm.AllModels {
			m := strings.TrimSpace(raw)
			lower := strings.ToLower(m)
			if !IsGeminiModel(lower) || !strings.Contains(lower, "flash") || !strings.Contains(lower, "lite") {
				continue
			}
			v, _ := ExtractGeminiVersion(lower)
			if bestLite == "" || v.GreaterThan(bestLiteVer) {
				bestLite = m
				bestLiteVer = v
			}
		}
		if bestLite != "" {
			return bestLite
		}
		latestFlash := strings.TrimSpace(dm.LatestFlash)
		if latestFlash != "" && IsGeminiModel(latestFlash) && (len(dm.AllModels) == 0 || ContainsModelCaseInsensitive(dm.AllModels, latestFlash)) {
			return latestFlash
		}
		if strings.TrimSpace(dm.LatestHydrogen) != "" && IsGeminiModel(dm.LatestHydrogen) {
			return strings.TrimSpace(dm.LatestHydrogen)
		}
		if strings.TrimSpace(dm.LatestPro) != "" && IsGeminiModel(dm.LatestPro) {
			return strings.TrimSpace(dm.LatestPro)
		}
	}
	if m := strings.TrimSpace(GetLatestGeminiModel()); m != "" && IsGeminiModel(m) {
		return m
	}
	return DefaultGeminiModel
}

func buildWeeklyActivationArgs(model string) []string {
	args := []string{
		"--no-server",
		"--disable-slash-commands",
		"--mode", "plan",
		"--print-timeout", weeklyActivationTimeout.String(),
		"--output-format", "json",
	}
	if model != "" {
		args = append(args, "--model", model)
		if eff := ClampEffortForModel(model, "low"); eff != "" {
			args = append(args, "--effort", eff)
		}
	}
	args = append(args, "--print", weeklyActivationPrompt)
	return args
}

func stripHerdrSwitchEnv(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "HERDR_PANE_ID=") ||
			strings.HasPrefix(entry, "HERDR_SOCKET_PATH=") ||
			strings.HasPrefix(entry, SwitchFileEnvVar+"=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func buildWeeklyActivationEnv(profileName, profileDir, realUserHome string) []string {
	envMap := map[string]string{
		"AGYS_PROFILE":                     profileName,
		"AGYS_REAL_HOME":                   realUserHome,
		"HOME":                             profileDir,
		"USERPROFILE":                      profileDir,
		"GEMINI_DIR":                       filepath.Join(profileDir, ".gemini"),
		"GEMINI_CLI_DIR":                   filepath.Join(profileDir, ".gemini", "antigravity-cli"),
		"ANTIGRAVITY_DIR":                  filepath.Join(profileDir, ".gemini", "antigravity-cli"),
		"XDG_CONFIG_HOME":                  filepath.Join(profileDir, ".config"),
		"XDG_DATA_HOME":                    filepath.Join(profileDir, ".local", "share"),
		"XDG_CACHE_HOME":                   filepath.Join(profileDir, ".cache"),
		"NO_COLOR":                         "1",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
		"AGYS_INTERNAL_EXEC":               "1",
		"AGYS_NO_KEEPALIVE":                "1",
		"AGYS_NO_PROFILE_SWITCH":           "1",
		"AGYS_NO_STATUSLINE":               "1",
		"AGYS_NO_AUTO_ACTIVATE":            "1",
		"AGYS_SKIP_KEYCHAIN":               "1",
		"PATH":                             SanitizeProfilePath(os.Getenv("PATH"), realUserHome, profileDir),
	}
	applySharedCacheEnv(envMap, realUserHome)
	return stripHerdrSwitchEnv(SanitizeAgyEnv(os.Environ(), envMap))
}

func parseActivationJSONError(stdout []byte) string {
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var payload struct {
		IsError bool            `json:"is_error"`
		Error   json.RawMessage `json:"error"`
		Result  string          `json:"result"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return ""
	}
	if len(payload.Error) > 0 && !bytes.Equal(bytes.TrimSpace(payload.Error), []byte("null")) {
		var errStr string
		if json.Unmarshal(payload.Error, &errStr) == nil {
			if s := strings.TrimSpace(errStr); s != "" {
				return s
			}
		}
		var errObj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(payload.Error, &errObj) == nil {
			if s := strings.TrimSpace(errObj.Message); s != "" {
				return s
			}
		}
		return strings.TrimSpace(string(payload.Error))
	}
	if payload.IsError {
		if s := strings.TrimSpace(payload.Result); s != "" {
			return s
		}
		if s := strings.TrimSpace(payload.Message); s != "" {
			return s
		}
		return "agy reported is_error=true"
	}
	return ""
}

func runWeeklyActivationPrompt(ctx context.Context, profileName, model string) error {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return err
	}
	_ = SyncAllTokenLocations(profileDir)
	realUserHome, _ := GetRealUserHome()

	tmpDir, err := os.MkdirTemp("", "agys-activate-*")
	if err != nil {
		return fmt.Errorf("failed to create temp directory: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	runCtx, cancel := context.WithTimeout(ctx, weeklyActivationTimeout+10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, GetAgyPath(), buildWeeklyActivationArgs(model)...)
	cmd.Dir = tmpDir
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = buildWeeklyActivationEnv(profileName, profileDir, realUserHome)

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if len(detail) > 240 {
			detail = detail[:240] + "..."
		}
		if detail != "" {
			return fmt.Errorf("agy activation prompt failed: %w (%s)", err, detail)
		}
		return fmt.Errorf("agy activation prompt failed: %w", err)
	}
	if jsonErr := parseActivationJSONError(stdout.Bytes()); jsonErr != "" {
		if len(jsonErr) > 240 {
			jsonErr = jsonErr[:240] + "..."
		}
		return fmt.Errorf("agy activation prompt failed: %s", jsonErr)
	}
	return nil
}

func withActivationLock(ctx context.Context, profileCount int, fn func() error) error {
	agysDir, err := GetAgysDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(agysDir, 0700); err != nil {
		return err
	}
	lockPath := filepath.Join(agysDir, weeklyActivationLockFilename)
	fileLock := flock.New(lockPath)
	lockCtx := ctx
	if lockCtx == nil {
		lockCtx = context.Background()
	}
	if _, hasDeadline := lockCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		lockCtx, cancel = context.WithTimeout(lockCtx, ActivationTimeoutForCount(profileCount))
		defer cancel()
	}
	locked, err := fileLock.TryLockContext(lockCtx, 100*time.Millisecond)
	if err != nil {
		return fmt.Errorf("failed to acquire activation lock %s: %w", lockPath, err)
	}
	if !locked {
		return fmt.Errorf("another weekly activation process is already running")
	}
	defer func() { _ = fileLock.Unlock() }()
	return fn()
}

// ActivateUnactivatedProfiles inspects target (or all enabled) profiles and sends one minimal
// Gemini prompt to each profile whose weekly quota is still 100% (unactivated) and 5h quota >= 50%.
// Prompts run sequentially under an exclusive lock using isolated file-based token storage.
func ActivateUnactivatedProfiles(ctx context.Context, opts ActivateOptions) ([]ProfileActivationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cooldown := opts.Cooldown
	if cooldown <= 0 {
		cooldown = WeeklyActivationCooldown
	}

	var targets []string
	if len(opts.Profiles) > 0 {
		seen := make(map[string]bool, len(opts.Profiles))
		for _, raw := range opts.Profiles {
			name := strings.TrimSpace(raw)
			if name == "" || seen[name] {
				continue
			}
			exists, _, err := Exists(name)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, fmt.Errorf("profile %q does not exist", name)
			}
			seen[name] = true
			targets = append(targets, name)
		}
	} else {
		var err error
		targets, err = ListEnabled()
		if err != nil {
			return nil, err
		}
	}
	if len(targets) == 0 {
		return []ProfileActivationResult{}, nil
	}

	excludeSet := make(map[string]bool, len(opts.Exclude))
	for _, name := range opts.Exclude {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			excludeSet[trimmed] = true
		}
	}

	results := make([]ProfileActivationResult, len(targets))
	var toQuery []int
	for i, name := range targets {
		res := ProfileActivationResult{
			ProfileName:  name,
			FiveHBefore:  -1,
			WeeklyBefore: -1,
		}
		switch {
		case excludeSet[name]:
			res.Status = ActivationStatusSkippedActiveSession
			res.Message = "active foreground session"
		case IsDisabled(name):
			res.Status = ActivationStatusSkippedDisabled
			res.Message = "profile is disabled"
		case !HasProfileToken(name):
			res.Status = ActivationStatusSkippedNoToken
			res.Message = "no OAuth token on disk"
		default:
			toQuery = append(toQuery, i)
		}
		results[i] = res
	}

	fetchFn := activateFetchQuotaFn
	if opts.Fresh {
		fetchFn = activateFetchQuotaFreshFn
	}

	if len(toQuery) > 0 {
		maxWorkers := activateQuotaMaxConcurrency
		if maxWorkers > len(toQuery) {
			maxWorkers = len(toQuery)
		}
		sem := make(chan struct{}, maxWorkers)
		summaries := make([]*QuotaSummary, len(targets))
		fetchErrs := make([]error, len(targets))
		var wg sync.WaitGroup
		for _, idx := range toQuery {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					fetchErrs[i] = ctx.Err()
					return
				}
				summaries[i], fetchErrs[i] = fetchFn(ctx, targets[i])
			}(idx)
		}
		wg.Wait()

		state, _ := readWeeklyActivationState()
		now := activateNowFn()
		model := ResolveActivationModel()
		var toActivate []int

		for _, idx := range toQuery {
			res := &results[idx]
			if fetchErrs[idx] != nil {
				res.Status = ActivationStatusFailed
				res.Error = fetchErrs[idx].Error()
				continue
			}
			summary := summaries[idx]
			score5H := Calculate5HQuotaScore(summary)
			scoreWk := CalculateWeeklyQuotaScore(summary)
			res.FiveHBefore = score5H
			res.WeeklyBefore = scoreWk

			if scoreWk < 0 {
				res.Status = ActivationStatusAlreadyActive
				res.Message = "no weekly quota bucket reported"
				continue
			}
			if scoreWk < QuotaThresholdWeeklyUnactivated-1e-6 {
				res.Status = ActivationStatusAlreadyActive
				res.Message = fmt.Sprintf("weekly quota at %.1f%%", scoreWk*100)
				continue
			}
			if score5H < QuotaThresholdPreferred-1e-6 {
				res.Status = ActivationStatusSkippedLow5H
				res.Message = fmt.Sprintf("5h quota %.1f%% < 50%%", score5H*100)
				continue
			}
			if !opts.Force {
				if last, ok := state[res.ProfileName]; ok && isWithinCooldown(last, now, cooldown) {
					res.Status = ActivationStatusSkippedCooldown
					remaining := cooldown - now.Sub(last)
					res.Message = fmt.Sprintf("recently activated (%s left in cooldown)", remaining.Round(time.Minute))
					continue
				}
			}

			res.Model = model
			if opts.DryRun {
				res.Status = ActivationStatusWouldActivate
				res.Message = "weekly quota is 100% (unactivated)"
				continue
			}
			toActivate = append(toActivate, idx)
		}

		if len(toActivate) > 0 {
			lockErr := withActivationLock(ctx, len(toActivate), func() error {
				latestState, _ := readWeeklyActivationState()
				for _, idx := range toActivate {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					res := &results[idx]
					curNow := activateNowFn()
					if !opts.Force {
						if last, ok := latestState[res.ProfileName]; ok && isWithinCooldown(last, curNow, cooldown) {
							res.Status = ActivationStatusSkippedCooldown
							remaining := cooldown - curNow.Sub(last)
							res.Message = fmt.Sprintf("recently activated (%s left in cooldown)", remaining.Round(time.Minute))
							continue
						}
					}

					if err := activateRunPromptFn(ctx, res.ProfileName, res.Model); err != nil {
						res.Status = ActivationStatusFailed
						res.Error = err.Error()
						continue
					}

					saveErr := recordWeeklyActivation(res.ProfileName, curNow)
					latestState[res.ProfileName] = curNow
					res.Status = ActivationStatusActivated

					// Best-effort refresh so disk cache and displayed numbers reflect post-activation quota.
					refreshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
					updated, refreshErr := activateFetchQuotaFreshFn(refreshCtx, res.ProfileName)
					cancel()
					if refreshErr == nil && updated != nil {
						f5 := Calculate5HQuotaScore(updated)
						fw := CalculateWeeklyQuotaScore(updated)
						if f5 >= 0 {
							res.FiveHAfter = &f5
						}
						if fw >= 0 {
							res.WeeklyAfter = &fw
						}
					}
					if res.WeeklyAfter != nil && *res.WeeklyAfter >= QuotaThresholdWeeklyUnactivated-1e-6 {
						res.Message = "prompt sent; server still reports 100% (cooldown active)"
					} else if res.WeeklyAfter != nil {
						res.Message = fmt.Sprintf("weekly quota now %.1f%%", *res.WeeklyAfter*100)
					} else {
						res.Message = "prompt sent"
					}
					if saveErr != nil {
						res.Message += fmt.Sprintf("; warning: failed to save cooldown (%v)", saveErr)
					}
				}
				return nil
			})
			if lockErr != nil {
				for _, idx := range toActivate {
					if results[idx].Status == "" {
						results[idx].Status = ActivationStatusFailed
						results[idx].Error = lockErr.Error()
					}
				}
			}
		}
	}

	return results, nil
}

// RenderActivationTable writes a concise human-readable summary of weekly activation results.
func RenderActivationTable(w io.Writer, results []ProfileActivationResult) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROFILE\tSTATUS\t5H\tWEEKLY\tDETAIL")
	for _, r := range results {
		fiveHStr := "-"
		if r.FiveHBefore >= 0 {
			fiveHStr = fmt.Sprintf("%.1f%%", r.FiveHBefore*100)
		}
		wkStr := "-"
		if r.WeeklyBefore >= 0 {
			wkStr = fmt.Sprintf("%.1f%%", r.WeeklyBefore*100)
			if r.WeeklyAfter != nil && r.Status == ActivationStatusActivated {
				wkStr = fmt.Sprintf("%.1f%% -> %.1f%%", r.WeeklyBefore*100, *r.WeeklyAfter*100)
			}
		}
		detail := r.Message
		if r.Error != "" {
			detail = r.Error
		}
		if r.Model != "" && (r.Status == ActivationStatusActivated || r.Status == ActivationStatusWouldActivate) {
			if detail != "" {
				detail = fmt.Sprintf("[%s] %s", r.Model, detail)
			} else {
				detail = fmt.Sprintf("[%s]", r.Model)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.ProfileName, r.Status, fiveHStr, wkStr, detail)
	}
	_ = tw.Flush()
}

func weeklyActivationPIDPath(agysDir string) string {
	return filepath.Join(agysDir, weeklyActivationPIDFilename)
}

func isWeeklyActivatorRunning(agysDir string) bool {
	data, err := os.ReadFile(weeklyActivationPIDPath(agysDir))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	return IsProcessAlive(pid)
}

func spawnWeeklyActivatorProcess(excludeProfile string) (int, error) {
	exePath, err := os.Executable()
	if err != nil {
		return 0, err
	}
	args := []string{"__activate-weekly"}
	if strings.TrimSpace(excludeProfile) != "" {
		args = append(args, strings.TrimSpace(excludeProfile))
	}
	cmd := exec.Command(exePath, args...)
	cmd.Env = stripHerdrSwitchEnv(SanitizeAgyEnv(os.Environ(), map[string]string{
		NoAutoActivateEnvVar: "1",
		"AGYS_NO_KEEPALIVE":  "1",
		"AGYS_INTERNAL_EXEC": "1",
		"AGYS_SKIP_KEYCHAIN": "1",
	}))
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	SetupDetachedProcess(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	// Reap the detached process when it exits without calling Process.Release(),
	// which races with Wait() and can leave a defunct child.
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

// ArmWeeklyActivation spawns a detached background worker to check and activate
// any other enabled profile whose weekly quota is still 100% (unactivated).
// It is a safe no-op if blocked by env, another worker is already running, or no
// other enabled profile with a token exists.
func ArmWeeklyActivation(excludeProfile string) {
	if isAutoActivateBlocked() {
		return
	}
	enabled, err := ListEnabled()
	if err != nil || len(enabled) == 0 {
		return
	}
	hasCandidate := false
	for _, name := range enabled {
		if name != excludeProfile && !IsAuto(name) && HasProfileToken(name) {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return
	}

	agysDir, dirErr := GetAgysDir()
	if dirErr == nil && isWeeklyActivatorRunning(agysDir) {
		return
	}

	pid, err := activateSpawnFn(excludeProfile)
	if err != nil || pid <= 0 {
		return
	}
	if dirErr == nil {
		_ = WriteFileAtomic(weeklyActivationPIDPath(agysDir), []byte(strconv.Itoa(pid)+"\n"), 0600)
	}
}
