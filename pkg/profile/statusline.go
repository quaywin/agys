package profile

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	sessionContextFilename = ".session_context"
	statuslineBackupFile   = "statusline.original.json"
)

// SessionContextState stores cached context window metrics for an active session.
type SessionContextState struct {
	UsedPercentage      float64   `json:"used_percentage"`
	InputTokens         int64     `json:"input_tokens,omitempty"`
	CacheReadTokens     int64     `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int64     `json:"cache_creation_tokens,omitempty"`
	ModelID             string    `json:"model_id,omitempty"`
	ModelDisplayName    string    `json:"model_display_name,omitempty"`
	ConversationTitle   string    `json:"conversation_title,omitempty"`
	ConversationID      string    `json:"conversation_id,omitempty"`
	Cost                float64   `json:"cost,omitempty"`
	Effort              string    `json:"effort,omitempty"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// StatusLineQuotaBucket represents a single quota bucket entry in the statusLine JSON payload.
type StatusLineQuotaBucket struct {
	RemainingFraction    *float64 `json:"remaining_fraction"`
	RemainingFractionAlt *float64 `json:"remainingFraction"`
	ResetTime            string   `json:"reset_time"`
	ResetTimeAlt         string   `json:"resetTime"`
	ResetInSeconds       uint64   `json:"reset_in_seconds"`
	ResetInSecondsAlt    uint64   `json:"resetInSeconds"`
}

// StatusLinePayload represents the JSON payload streamed to stdin by Antigravity CLI statusLine command.
type StatusLinePayload struct {
	ConversationID       string  `json:"conversation_id,omitempty"`
	SessionID            string  `json:"session_id,omitempty"`
	ConversationTitle    string  `json:"conversation_title"`
	ConversationTitleAlt string  `json:"conversationTitle,omitempty"`
	Title                string  `json:"title,omitempty"`
	Cost                 float64 `json:"cost"`
	Effort               string  `json:"effort,omitempty"`
	ReasoningEffort      string  `json:"reasoning_effort,omitempty"`
	Model                struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"model"`
	ContextWindow *struct {
		UsedPercentage float64 `json:"used_percentage"`
		CurrentUsage   struct {
			InputTokens         int64 `json:"input_tokens"`
			CacheReadTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"current_usage"`
	} `json:"context_window"`
	ContextWindowAlt *struct {
		UsedPercentage float64 `json:"usedPercentage"`
	} `json:"contextWindow"`
	Quota map[string]StatusLineQuotaBucket `json:"quota"`
}

// SessionContextKeyEnvVar overrides the isolation key used for per-session context cache files.
const SessionContextKeyEnvVar = "AGYS_SESSION_KEY"

// ResolveSessionContextKey returns the isolation key for the current session's context cache.
// Precedence: AGYS_SESSION_KEY > HERDR_PANE_ID > terminal multiplexer/tab env vars > "".
// Keeping HERDR_PANE_ID ahead of generic terminal env vars preserves alignment with Herdr pane lookups.
func ResolveSessionContextKey() string {
	for _, envKey := range []string{
		SessionContextKeyEnvVar,
		"HERDR_PANE_ID",
		"TMUX_PANE",
		"TERM_SESSION_ID",
		"WEZTERM_PANE",
		"KITTY_WINDOW_ID",
		"WT_SESSION",
	} {
		if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
			return val
		}
	}
	return ""
}

func getSessionContextPathForPane(profileDir, paneID string) string {
	if paneID != "" {
		sanitized := strings.ReplaceAll(paneID, ":", "_")
		sanitized = strings.ReplaceAll(sanitized, "/", "_")
		sanitized = strings.ReplaceAll(sanitized, "\\", "_")
		sanitized = strings.ReplaceAll(sanitized, "..", "_")
		return filepath.Join(profileDir, fmt.Sprintf(".session_context_%s.json", sanitized))
	}
	return filepath.Join(profileDir, sessionContextFilename)
}

func getSessionContextPath(profileDir string) string {
	return getSessionContextPathForPane(profileDir, ResolveSessionContextKey())
}

// SaveSessionContextForPane saves session context for a specific pane.
func SaveSessionContextForPane(profileDir, paneID string, state *SessionContextState) error {
	if profileDir == "" || state == nil {
		return nil
	}
	state.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	targetPath := getSessionContextPathForPane(profileDir, paneID)
	return WriteFileAtomicNoSync(targetPath, data, 0600)
}

// SaveSessionContext saves the context window percentage and metrics to the profile directory.
func SaveSessionContext(profileDir string, state *SessionContextState) error {
	return SaveSessionContextForPane(profileDir, ResolveSessionContextKey(), state)
}

// MigrateSessionContextForPane copies the cached session context (title, context %, cost)
// for paneID from srcProfileDir to destProfileDir when switching profiles mid-conversation.
// It only copies if the stored conversation ID is empty or matches convID.
func MigrateSessionContextForPane(srcProfileDir, destProfileDir, paneID, convID string) {
	if srcProfileDir == "" || destProfileDir == "" || paneID == "" || srcProfileDir == destProfileDir {
		return
	}
	state, ok := GetSessionContextStateForPane(srcProfileDir, paneID)
	if !ok || state == nil {
		return
	}
	if convID != "" && state.ConversationID != "" && state.ConversationID != convID {
		return
	}
	_ = SaveSessionContextForPane(destProfileDir, paneID, state)
}

// ResetSessionContext removes the cached session context file for a profile.
func ResetSessionContext(profileDir string) error {
	if profileDir == "" {
		return nil
	}
	targetPath := getSessionContextPath(profileDir)
	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// GetSessionContextStateForPane returns the cached session context state for a specific pane.
func GetSessionContextStateForPane(profileDir, paneID string) (*SessionContextState, bool) {
	if profileDir == "" {
		return nil, false
	}
	targetPath := getSessionContextPathForPane(profileDir, paneID)
	data, err := os.ReadFile(targetPath)
	if err != nil {
		return nil, false
	}

	var state SessionContextState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, false
	}

	return &state, true
}

// GetSessionContextState returns the cached session context state if valid.
func GetSessionContextState(profileDir string) (*SessionContextState, bool) {
	return GetSessionContextStateForPane(profileDir, ResolveSessionContextKey())
}

// GetSessionContext returns the cached context window percentage (0-100) if valid and not expired (TTL 2 hours).
func GetSessionContext(profileDir string) (int, bool) {
	state, ok := GetSessionContextState(profileDir)
	if !ok || state == nil {
		return 0, false
	}
	if time.Since(state.UpdatedAt) > 2*time.Hour {
		return 0, false
	}
	pct := int(state.UsedPercentage + 0.5)
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	return pct, true
}

// FormatCost formats a dollar cost amount with 2 to 4 decimal places (e.g. $0.00, $0.0042, $1.25).
func FormatCost(cost float64) string {
	if cost <= 0 {
		return "$0.00"
	}
	s := fmt.Sprintf("%.4f", cost)
	s = strings.TrimRight(s, "0")
	if strings.HasSuffix(s, ".") {
		s += "00"
	} else {
		parts := strings.Split(s, ".")
		if len(parts) == 2 && len(parts[1]) < 2 {
			s += strings.Repeat("0", 2-len(parts[1]))
		}
	}
	if strings.HasPrefix(s, ".") {
		s = "0" + s
	}
	return "$" + s
}

// HandleStatusLine processes the statusLine input from Antigravity CLI, updates local session cache,
// renders the CLI footer (unless AGYS_NO_STATUSLINE is set), pushes metadata to Herdr (unless
// AGYS_NO_HERDR_SYNC is set), and chains any preserved statusLine command when footer output is enabled.
func HandleStatusLine(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if os.Getenv("AGYS_INTERNAL_EXEC") != "" {
		return nil
	}
	if IsStatusLineDisabled() && (IsHerdrSyncDisabled() || !IsInHerdrEnvironment()) {
		return nil
	}

	var input []byte
	if stdin != nil {
		input, _ = io.ReadAll(stdin)
	}

	var payload StatusLinePayload
	if len(input) > 0 {
		_ = json.Unmarshal(input, &payload)
	}

	// Resolve active profile and profile directory from current session environment
	currentProfile, profileDir := ResolveProfileFromEnv()

	// Extract context window metrics
	var ctxUsedPct float64
	var hasCtx bool
	var inputTokens, cacheReadTokens, cacheCreationTokens int64

	if payload.ContextWindow != nil {
		ctxUsedPct = payload.ContextWindow.UsedPercentage
		hasCtx = true
		inputTokens = payload.ContextWindow.CurrentUsage.InputTokens
		cacheReadTokens = payload.ContextWindow.CurrentUsage.CacheReadTokens
		cacheCreationTokens = payload.ContextWindow.CurrentUsage.CacheCreationTokens
	} else if payload.ContextWindowAlt != nil {
		ctxUsedPct = payload.ContextWindowAlt.UsedPercentage
		hasCtx = true
	}

	rawModel := payload.Model.ID
	if rawModel == "" {
		rawModel = payload.Model.DisplayName
	}
	_, embeddedEffort := SplitModelAndEffort(rawModel)
	if embeddedEffort == "" && payload.Model.DisplayName != "" {
		_, embeddedEffort = SplitModelAndEffort(payload.Model.DisplayName)
	}
	activeModel := rawModel
	if profileDir != "" {
		activeModel = ResolveActiveModel(profileDir, rawModel)
	} else if activeModel != "" {
		activeModel = NormalizeModelName(activeModel)
	}

	var existingState *SessionContextState
	if profileDir != "" {
		existingState, _ = GetSessionContextState(profileDir)
	}

	convID := payload.ConversationID
	if convID == "" {
		convID = payload.SessionID
	}
	if convID == "" && existingState != nil && existingState.ConversationID != "" {
		convID = existingState.ConversationID
	}

	costVal := payload.Cost
	payloadEffort := strings.ToLower(strings.TrimSpace(payload.Effort))
	if payloadEffort == "" {
		payloadEffort = strings.ToLower(strings.TrimSpace(payload.ReasoningEffort))
	}
	var effortVal string
	if IsOrchestratorModel(activeModel) {
		if embeddedEffort != "" {
			effortVal = clampEffortForDisplay(activeModel, embeddedEffort)
		}
		if effortVal == "" && profileDir != "" && convID != "" {
			effortVal = ResolveEffortFromTranscript(profileDir, convID, activeModel)
		}
		if effortVal == "" && profileDir != "" {
			// Check orchestrator.planner / explicit settings before falling back to payloadEffort
			effortVal = readProfileOrchestratorEffort(profileDir, activeModel)
		}
		if effortVal == "" && payloadEffort != "" {
			effortVal = clampEffortForDisplay(activeModel, payloadEffort)
		}
		if effortVal == "" {
			if profileDir != "" {
				effortVal = ResolveActiveEffort(profileDir, activeModel, "")
			} else {
				effortVal = DefaultGeminiEffort
			}
		}
	} else {
		effortVal = payloadEffort
		if effortVal == "" && embeddedEffort != "" && ModelSupportsEffort(activeModel) {
			effortVal = embeddedEffort
		}
		if effortVal == "" && profileDir != "" && convID != "" {
			effortVal = ResolveEffortFromTranscript(profileDir, convID, activeModel)
		}
		if effortVal == "" {
			if profileDir != "" {
				effortVal = ResolveActiveEffort(profileDir, activeModel, "")
			} else if ModelSupportsEffort(activeModel) {
				effortVal = DefaultGeminiEffort
			}
		}
	}
	convTitle := payload.ConversationTitle
	if convTitle == "" {
		convTitle = payload.ConversationTitleAlt
	}
	if convTitle == "" {
		convTitle = payload.Title
	}
	if convTitle == "" && existingState != nil && existingState.ConversationTitle != "" {
		if convID == "" || existingState.ConversationID == "" || existingState.ConversationID == convID {
			convTitle = existingState.ConversationTitle
		}
	}
	if convTitle == "" && profileDir != "" && convID != "" {
		convTitle = ResolveConversationTitle(profileDir, convID)
	}
	if convTitle != "" {
		convTitle = CleanPromptSummary(convTitle)
		if convTitle == "(No prompt summary)" {
			convTitle = ""
		}
	}

	if profileDir != "" && (hasCtx || convTitle != "" || payload.Cost > 0 || convID != "") {
		state := &SessionContextState{
			UsedPercentage:      ctxUsedPct,
			InputTokens:         inputTokens,
			CacheReadTokens:     cacheReadTokens,
			CacheCreationTokens: cacheCreationTokens,
			ModelID:             payload.Model.ID,
			ModelDisplayName:    payload.Model.DisplayName,
			ConversationTitle:   convTitle,
			ConversationID:      convID,
			Cost:                payload.Cost,
			Effort:              effortVal,
		}
		if existingState != nil {
			isSameConv := true
			if convID != "" && existingState.ConversationID != "" && convID != existingState.ConversationID {
				isSameConv = false
			}
			if isSameConv {
				if !hasCtx {
					state.UsedPercentage = existingState.UsedPercentage
					state.InputTokens = existingState.InputTokens
					state.CacheReadTokens = existingState.CacheReadTokens
					state.CacheCreationTokens = existingState.CacheCreationTokens
				} else if state.InputTokens == 0 && existingState.InputTokens > 0 {
					state.InputTokens = existingState.InputTokens
					state.CacheReadTokens = existingState.CacheReadTokens
					state.CacheCreationTokens = existingState.CacheCreationTokens
				}
				if state.ConversationTitle == "" && existingState.ConversationTitle != "" {
					state.ConversationTitle = existingState.ConversationTitle
				}
				if state.ConversationID == "" {
					state.ConversationID = existingState.ConversationID
				}
				if state.Cost == 0 {
					state.Cost = existingState.Cost
				}
			}
			if state.ModelID == "" {
				state.ModelID = existingState.ModelID
			}
			if state.ModelDisplayName == "" {
				state.ModelDisplayName = existingState.ModelDisplayName
			}
			if state.Effort == "" && NormalizeModelName(existingState.ModelID) == activeModel {
				state.Effort = existingState.Effort
			}
		}
		if existingState == nil || !isSessionContextStateEqual(existingState, state) {
			_ = SaveSessionContext(profileDir, state)
		}
		costVal = state.Cost
		if state.Effort != "" {
			effortVal = state.Effort
		}
	}

	// If active model is provided in payload, update .active_model, .active_effort caches and settings.json only if changed
	if payload.Model.ID != "" && profileDir != "" {
		activeModelPath := filepath.Join(profileDir, ".active_model")
		if curr, err := os.ReadFile(activeModelPath); err != nil || strings.TrimSpace(string(curr)) != payload.Model.ID {
			_ = WriteFileAtomicNoSync(activeModelPath, []byte(payload.Model.ID+"\n"), 0600)
		}
		settingsTarget := payload.Model.ID
		if effortVal != "" && ModelSupportsEffort(activeModel) && !IsOrchestratorModel(activeModel) {
			if _, idEff := SplitModelAndEffort(payload.Model.ID); idEff == "" {
				settingsTarget = FormatModelWithEffort(activeModel, effortVal)
			}
		}
		SyncModelToSettings(profileDir, settingsTarget)
	}
	if effortVal != "" && profileDir != "" && ModelSupportsEffort(activeModel) {
		activeEffortPath := filepath.Join(profileDir, ".active_effort")
		if currEff, err := os.ReadFile(activeEffortPath); err != nil || strings.TrimSpace(string(currEff)) != effortVal {
			_ = WriteFileAtomicNoSync(activeEffortPath, []byte(effortVal+"\n"), 0600)
		}
	}

	// Retrieve real-time quota details for CLI statusline footer (0ms non-blocking)
	var quotaDetails *ModelQuotaDetails

	// 1. Check local cache (0ms, Stale-While-Revalidate with async background refresh)
	if currentProfile != "" {
		if fast, ok := GetProfileFullQuotaDetailsFast(currentProfile, activeModel); ok && fast != nil {
			quotaDetails = fast
		}
	}

	// 2. Overlay or fallback to real-time quota provided in stdin payload by Antigravity CLI (0ms)
	if len(payload.Quota) > 0 {
		if fb := parsePayloadQuota(payload.Quota, activeModel); fb != nil {
			if quotaDetails == nil {
				quotaDetails = fb
			} else {
				if fb.Fraction5H >= 0 {
					quotaDetails.Fraction5H = fb.Fraction5H
					if !fb.ResetTime5H.IsZero() {
						quotaDetails.ResetTime5H = fb.ResetTime5H
						// Always overwrite, including "" for a full window, so a
						// normalized (expired→100%) payload clears the cached
						// countdown instead of leaving "100% (2h15m)" behind.
						quotaDetails.CompactReset5H = fb.CompactReset5H
					}
				}
				if fb.FractionWeekly >= 0 {
					quotaDetails.FractionWeekly = fb.FractionWeekly
					if !fb.ResetTimeWeekly.IsZero() {
						quotaDetails.ResetTimeWeekly = fb.ResetTimeWeekly
						quotaDetails.CompactResetWeekly = fb.CompactResetWeekly
					}
				}
				if fb.GroupName != "" {
					quotaDetails.GroupName = fb.GroupName
				}
			}
			if currentProfile != "" {
				_ = UpdateCachedQuotaFractions(currentProfile, activeModel, quotaDetails)
			}
		}
	}

	// 3. Cold-cache fallback (e.g. brand new profile right after login in `agys add` before quota_cache.json exists)
	if quotaDetails == nil && currentProfile != "" && HasProfileToken(currentProfile) {
		fetchCtx, fetchCancel := context.WithTimeout(ctx, 2*time.Second)
		if fetched, fetchErr := GetProfileFullQuotaDetailsForModel(fetchCtx, currentProfile, activeModel); fetchErr == nil && fetched != nil {
			quotaDetails = fetched
		}
		fetchCancel()
	}

	// Format high-contrast real-time telemetry string for Antigravity CLI footer
	// unless footer output is explicitly suppressed (AGYS_NO_STATUSLINE=1).
	if !IsStatusLineDisabled() {
		useColor := os.Getenv("NO_COLOR") == ""
		ctxPct := int(ctxUsedPct + 0.5)
		statusLineStr := FormatStatusLineText(currentProfile, activeModel, effortVal, costVal, ctxPct, hasCtx, quotaDetails, useColor)

		if stdout != nil && statusLineStr != "" {
			fmt.Fprintln(stdout, statusLineStr)
		}
	}

	// Notify Herdr independently of footer rendering (honors AGYS_NO_HERDR_SYNC).
	NotifyHerdrStatusLineUpdate(ctx, currentProfile, activeModel, quotaDetails)

	// Chain previous statusLine command if one was preserved
	if !IsStatusLineDisabled() && profileDir != "" {
		chainPreviousStatusLine(ctx, profileDir, input, stdout, stderr)
	}

	return nil
}

func parsePayloadQuota(quotaMap map[string]StatusLineQuotaBucket, activeModel ...string) *ModelQuotaDetails {
	if len(quotaMap) == 0 {
		return nil
	}
	details := &ModelQuotaDetails{
		Fraction5H:     -1.0,
		FractionWeekly: -1.0,
	}

	modelFilter := ""
	if len(activeModel) > 0 {
		modelFilter = strings.ToLower(strings.TrimSpace(activeModel[0]))
	}
	is3P := Is3PModel(modelFilter)

	if is3P {
		details.GroupName = "Claude and GPT models"
	} else {
		details.GroupName = "Gemini Models"
	}

	// Sort keys deterministically to avoid random Go map iteration order
	keys := make([]string, 0, len(quotaMap))
	for k := range quotaMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Raw (pre-normalization) weekly fraction, for the fresh-account synthesis
	// gate below — a stale weekly bucket normalized to 100% must not fabricate
	// a full 5H reading.
	rawWeekly := -1.0

	processKey := func(key string) {
		q := quotaMap[key]
		k := strings.ToLower(key)

		var frac float64
		switch {
		case q.RemainingFraction != nil:
			frac = *q.RemainingFraction
		case q.RemainingFractionAlt != nil:
			frac = *q.RemainingFractionAlt
		default:
			// Bucket omitted remaining_fraction (e.g. agy 1.5.30 when quota info is unavailable): do not fabricate 0%.
			return
		}
		rTime := q.ResetTime
		if rTime == "" {
			rTime = q.ResetTimeAlt
		}
		resetSec := q.ResetInSeconds
		if resetSec == 0 && q.ResetInSecondsAlt > 0 {
			resetSec = q.ResetInSecondsAlt
		}
		var parsedReset time.Time
		if rTime != "" {
			if tVal, tErr := time.Parse(time.RFC3339, rTime); tErr == nil {
				parsedReset = tVal
			} else if tVal, tErr := time.Parse("2006-01-02T15:04:05Z", rTime); tErr == nil {
				parsedReset = tVal
			}
		} else if resetSec > 0 {
			parsedReset = time.Now().Add(time.Duration(resetSec) * time.Second)
		}
		is5HWin, isWeekly := classifyQuotaKeyWindow(k)
		is5H := is5HWin || (strings.Contains(k, "gemini") && !isWeekly) || (strings.Contains(k, "3p") && !isWeekly)
		// A window whose reset time already passed reads as fully available —
		// the payload on disk can predate the boundary.
		rawFrac := frac
		frac = EffectiveRemainingFraction(frac, parsedReset)

		if isWeekly && details.FractionWeekly < 0 {
			details.FractionWeekly = frac
			details.ResetTimeWeekly = parsedReset
			details.CompactResetWeekly = FormatCompactResetTime(parsedReset, frac)
			rawWeekly = rawFrac
		} else if is5H && details.Fraction5H < 0 {
			details.Fraction5H = frac
			details.ResetTime5H = parsedReset
			details.CompactReset5H = FormatCompactResetTime(parsedReset, frac)
		}
	}

	// Pass 1: Preferred matching keys (Gemini keys for Gemini models, 3P keys for 3P models)
	for _, key := range keys {
		if is3P {
			if Is3PModel(key) {
				processKey(key)
			}
		} else {
			if IsGeminiModel(key) {
				processKey(key)
			}
		}
	}

	// Pass 2: Fallback to neutral/generic keys (e.g. "5h", "weekly") if missing in group-specific keys
	if details.Fraction5H < 0 || details.FractionWeekly < 0 {
		for _, key := range keys {
			if !Is3PModel(key) && !IsGeminiModel(key) {
				processKey(key)
			}
		}
	}

	// Fresh-account synthesis: a genuinely full (raw) weekly without a 5H
	// bucket reflects 100% 5H — but a stale weekly normalized to 100% above
	// must not fabricate it.
	if details.Fraction5H < 0 && rawWeekly >= 1.0 {
		details.Fraction5H = 1.0
	}

	if details.Fraction5H >= 0 || details.FractionWeekly >= 0 {
		return details
	}
	return nil
}

// FormatStatusLineText formats the real-time statusline text rendered in Antigravity CLI's footer bar.
// Layout: [profile] · % ctx · model (effort) · cost · 5H: % (reset) · Wk: % (reset)
// Example: [davidnguyen] · 5% ctx · gemini-3.7-flash (high) · $0.0042 · 5H: 95% (1h26m) · Wk: 79% (6h35m)
func FormatStatusLineText(profileName, modelName, effort string, cost float64, ctxPct int, hasCtx bool, quotaDetails *ModelQuotaDetails, useColor bool) string {
	var parts []string

	sep := " · "
	if useColor {
		sep = "\033[90m · \033[0m"
	}

	// 1. Profile Name
	if profileName != "" {
		pStr := fmt.Sprintf("[%s]", profileName)
		if useColor {
			pStr = fmt.Sprintf("\033[1;36m[%s]\033[0m", profileName)
		}
		parts = append(parts, pStr)
	}

	// 2. % Context Window
	if hasCtx {
		ctxStr := fmt.Sprintf("%d%% ctx", ctxPct)
		if useColor {
			if ctxPct >= 80 {
				ctxStr = fmt.Sprintf("\033[1;31m%s\033[0m", ctxStr)
			} else if ctxPct >= 50 {
				ctxStr = fmt.Sprintf("\033[33m%s\033[0m", ctxStr)
			} else {
				ctxStr = fmt.Sprintf("\033[36m%s\033[0m", ctxStr)
			}
		}
		parts = append(parts, ctxStr)
	}

	// 3. Active Model & Effort
	if modelName != "" {
		mStr := modelName
		if effort != "" {
			if useColor {
				mStr = fmt.Sprintf("\033[94m%s\033[0m \033[36m(%s)\033[0m", modelName, effort)
			} else {
				mStr = fmt.Sprintf("%s (%s)", modelName, effort)
			}
		} else {
			if useColor {
				mStr = fmt.Sprintf("\033[94m%s\033[0m", modelName)
			}
		}
		parts = append(parts, mStr)
	}

	// 4. Cumulative Cost (omitted when zero or unavailable)
	if cost > 0 {
		costStr := FormatCost(cost)
		if useColor {
			costStr = fmt.Sprintf("\033[32m%s\033[0m", costStr)
		}
		parts = append(parts, costStr)
	}

	// 5. 5H Quota
	if quotaDetails != nil && quotaDetails.Fraction5H >= 0 {
		pct5h := int(quotaDetails.Fraction5H*100 + 0.5)
		q5hStr := fmt.Sprintf("%d%%", pct5h)
		if quotaDetails.CompactReset5H != "" {
			q5hStr = fmt.Sprintf("%d%% (%s)", pct5h, quotaDetails.CompactReset5H)
		}
		if useColor {
			if pct5h >= 20 {
				q5hStr = fmt.Sprintf("\033[32m%s\033[0m", q5hStr)
			} else if pct5h > 5 {
				q5hStr = fmt.Sprintf("\033[33m%s\033[0m", q5hStr)
			} else {
				q5hStr = fmt.Sprintf("\033[1;31m%s\033[0m", q5hStr)
			}
		}
		parts = append(parts, q5hStr)
	}

	// 6. Weekly Quota
	if quotaDetails != nil && quotaDetails.FractionWeekly >= 0 {
		pctWk := int(quotaDetails.FractionWeekly*100 + 0.5)
		qWkStr := fmt.Sprintf("%d%%", pctWk)
		if quotaDetails.CompactResetWeekly != "" {
			qWkStr = fmt.Sprintf("%d%% (%s)", pctWk, quotaDetails.CompactResetWeekly)
		}
		if useColor {
			if pctWk >= 20 {
				qWkStr = fmt.Sprintf("\033[35m%s\033[0m", qWkStr)
			} else if pctWk > 5 {
				qWkStr = fmt.Sprintf("\033[33m%s\033[0m", qWkStr)
			} else {
				qWkStr = fmt.Sprintf("\033[1;31m%s\033[0m", qWkStr)
			}
		}
		parts = append(parts, qWkStr)
	}

	if len(parts) == 0 {
		return ""
	}

	return strings.Join(parts, sep)
}

func chainPreviousStatusLine(ctx context.Context, profileDir string, input []byte, stdout, stderr io.Writer) {
	backupPath := filepath.Join(profileDir, ".gemini", "config", statuslineBackupFile)
	data, err := os.ReadFile(backupPath)
	if err != nil || len(data) == 0 {
		return
	}

	var original struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(data, &original); err != nil || original.Command == "" {
		return
	}

	// Avoid infinite recursion if command points to agys statusline-hook
	if strings.Contains(original.Command, "statusline-hook") {
		return
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(cmdCtx, "cmd.exe", "/c", original.Command)
	} else {
		cmd = exec.CommandContext(cmdCtx, "sh", "-c", original.Command)
	}
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	_ = cmd.Run()
}

func isSessionContextStateEqual(a, b *SessionContextState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UsedPercentage == b.UsedPercentage &&
		a.ModelID == b.ModelID &&
		a.ModelDisplayName == b.ModelDisplayName &&
		a.ConversationTitle == b.ConversationTitle &&
		a.ConversationID == b.ConversationID &&
		a.Cost == b.Cost &&
		a.Effort == b.Effort
}

// IsStatusLineDisabled reports whether the statusLine footer and hook are disabled.
func IsStatusLineDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("AGYS_NO_STATUSLINE")))
	return v == "1" || v == "true" || v == "yes"
}

// RemoveStatusLineSettings removes the "statusLine" entry from settings.json across all product variants.
func RemoveStatusLineSettings(profileDir string) error {
	cliPath := filepath.Join(profileDir, ".gemini", "antigravity-cli", "settings.json")
	candidatePaths := []string{
		cliPath,
		filepath.Join(profileDir, ".gemini", "antigravity", "settings.json"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "settings.json"),
	}

	for _, sPath := range candidatePaths {
		data, err := os.ReadFile(sPath)
		if err != nil {
			continue
		}
		var settings map[string]interface{}
		if json.Unmarshal(data, &settings) != nil || settings == nil {
			continue
		}

		if _, ok := settings["statusLine"]; !ok {
			continue
		}
		delete(settings, "statusLine")

		out, err := json.MarshalIndent(settings, "", "  ")
		if err == nil {
			_ = WriteFileAtomic(sPath, []byte(string(out)+"\n"), 0600)
		}
	}
	return nil
}

// SyncStatusLineSettings configures the "statusLine" entry in settings.json to call agys statusline-hook,
// preserving any pre-existing custom statusLine command in statusline.original.json.
func SyncStatusLineSettings(profileDir string) error {
	if IsStatusLineDisabled() {
		return RemoveStatusLineSettings(profileDir)
	}

	cliPath := filepath.Join(profileDir, ".gemini", "antigravity-cli", "settings.json")
	candidatePaths := []string{
		cliPath,
		filepath.Join(profileDir, ".gemini", "antigravity", "settings.json"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "settings.json"),
	}

	hookCommand := "agys statusline-hook"

	for _, sPath := range candidatePaths {
		// Only auto-create directory for CLI settings; for GUI/IDE only update if already initialized
		if sPath != cliPath {
			if _, err := os.Stat(sPath); os.IsNotExist(err) {
				continue
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(sPath), 0700); err != nil {
				continue
			}
		}

		var settings map[string]interface{}
		data, err := os.ReadFile(sPath)
		if err == nil {
			_ = json.Unmarshal(data, &settings)
		}
		if settings == nil {
			settings = make(map[string]interface{})
		}

		// Check if already installed
		if sl, ok := settings["statusLine"].(map[string]interface{}); ok {
			if cmdStr, ok := sl["command"].(string); ok && strings.Contains(cmdStr, "statusline-hook") {
				continue
			}
			// Backup original statusLine if not already backed up
			backupPath := filepath.Join(profileDir, ".gemini", "config", statuslineBackupFile)
			if _, err := os.Stat(backupPath); os.IsNotExist(err) {
				_ = os.MkdirAll(filepath.Dir(backupPath), 0700)
				bData, _ := json.MarshalIndent(sl, "", "  ")
				_ = WriteFileAtomic(backupPath, bData, 0600)
			}
		}

		settings["statusLine"] = map[string]interface{}{
			"type":    "command",
			"command": hookCommand,
		}

		out, err := json.MarshalIndent(settings, "", "  ")
		if err == nil {
			_ = WriteFileAtomic(sPath, []byte(string(out)+"\n"), 0600)
		}
	}

	return nil
}

// ResolveConversationTitle attempts to find a meaningful conversation title from:
// 1. Brain transcript.jsonl by conversation ID
// 2. Profile history.jsonl by conversation ID
func ResolveConversationTitle(profileDir, convID string) string {
	if profileDir == "" || convID == "" {
		return ""
	}

	// 1. Check transcript.jsonl if convID is provided
	for _, subDir := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
		tPath := filepath.Join(profileDir, ".gemini", subDir, "brain", convID, ".system_generated", "logs", "transcript.jsonl")
		if title := ResolveConversationTitleFromTranscript(tPath); title != "" {
			return title
		}
	}

	// 2. Check history.jsonl by conversation ID
	for _, subDir := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
		hPath := filepath.Join(profileDir, ".gemini", subDir, "history.jsonl")
		f, err := os.Open(hPath)
		if err != nil {
			continue
		}

		scanner := bufio.NewScanner(f)
		buf := make([]byte, 128*1024)
		scanner.Buffer(buf, 1024*1024)

		var matchingTitles []string
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 || !bytes.Contains(line, []byte("display")) {
				continue
			}

			var item struct {
				Display        string `json:"display"`
				ConversationID string `json:"conversationId"`
			}
			if err := json.Unmarshal(line, &item); err == nil && item.ConversationID == convID && item.Display != "" {
				disp := strings.TrimSpace(item.Display)
				if !strings.HasPrefix(disp, "/") && !strings.HasPrefix(disp, "[AGYS_INTERNAL_") {
					cleaned := CleanPromptSummary(disp)
					if cleaned != "" && cleaned != "(No prompt summary)" && !strings.HasPrefix(cleaned, "/") {
						matchingTitles = append(matchingTitles, cleaned)
					}
				}
			}
		}
		_ = f.Close()

		if len(matchingTitles) > 0 {
			return matchingTitles[0]
		}
	}

	return ""
}

// ResolveConversationTitleFromTranscript extracts the initial user prompt from transcript.jsonl.
func ResolveConversationTitleFromTranscript(transcriptPath string) string {
	if transcriptPath == "" {
		return ""
	}
	f, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	lineCount := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			break
		}
		lineCount++
		if bytes.Contains(line, []byte("<USER_REQUEST>")) || bytes.Contains(line, []byte(`"USER_INPUT"`)) {
			var data struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			}
			if json.Unmarshal(line, &data) == nil && data.Content != "" {
				if data.Type != "" && data.Type != "USER_INPUT" {
					continue
				}
				prompt := data.Content
				match := UserRequestRegex.FindStringSubmatch(data.Content)
				if len(match) > 1 {
					prompt = match[1]
				}
				prompt = strings.TrimSpace(prompt)
				if prompt != "" && !strings.HasPrefix(prompt, "[AGYS_INTERNAL_") {
					cleaned := CleanPromptSummary(prompt)
					if cleaned != "" && cleaned != "(No prompt summary)" && !strings.HasPrefix(cleaned, "/") {
						return cleaned
					}
				}
			}
		}
		if lineCount > 100 || err != nil {
			break
		}
	}
	return ""
}
