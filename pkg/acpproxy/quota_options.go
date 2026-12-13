package acpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/session"
)

const (
	// ProfileConfigOptionID is the ACP configOptions ID for switching agys profiles.
	ProfileConfigOptionID = "agys_profile"
	// ProfileConfigCategory uses the built-in "thought_level" slot so Zed renders the active
	// profile name + quota directly on an inline composer button instead of hiding it under an icon.
	ProfileConfigCategory = "thought_level"
	// demotedThoughtLevelCategory moves the backend's Thinking Level option into the custom config icon menu.
	demotedThoughtLevelCategory = "_thought_level"
	// ProfileConfigName is the display label of the profile selector.
	ProfileConfigName = "Profile"

	// AutoApproveConfigOptionID controls whether session/request_permission prompts are auto-approved.
	AutoApproveConfigOptionID = "agys_auto_approve"
	AutoApproveConfigCategory = "_agys_auto_approve"
	// QuotaFallbackConfigOptionID controls automatic cross-profile migration on quota/rate-limit errors.
	QuotaFallbackConfigOptionID = "agys_quota_fallback"
	QuotaFallbackConfigCategory = "_agys_quota_fallback"
)

// ConfigSelectOption represents an individual item in an ACP select configOption.
type ConfigSelectOption struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ConfigOption represents an ACP SessionConfigOption of type "select".
type ConfigOption struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Description  string               `json:"description,omitempty"`
	Category     string               `json:"category,omitempty"`
	Type         string               `json:"type"`
	CurrentValue string               `json:"currentValue"`
	Options      []ConfigSelectOption `json:"options"`
}

// QuotaSnapshot holds normalized display metadata for a profile's quota and identity.
type QuotaSnapshot struct {
	Fraction5H         float64
	CompactReset5H     string
	FractionWeekly     float64
	CompactResetWeekly string
	Tier               string
	Email              string
	UpdatedAt          time.Time
}

// SessionListItem represents an ACP session/list entry with owning agys profile metadata.
type SessionListItem struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	Profile   string `json:"-"`
}

// ProfileCatalog abstracts profile discovery, auto-selection, and quota lookups for testability.
type ProfileCatalog interface {
	ListEnabledProfiles() ([]string, error)
	ResolveAutoProfile(ctx context.Context) (string, error)
	GetFastQuota(profileName, modelName string) *QuotaSnapshot
	RefreshQuota(ctx context.Context, profileName, modelName string) *QuotaSnapshot
	ExistsAndEnabled(profileName string) error
	FindProfileForSession(sessionID string) string
	MigrateConversation(convID, srcProfile, destProfile string) error
	ListAllSessions(ctx context.Context, cwd string, limit int) ([]SessionListItem, error)
	DeleteEmptySession(profileName, sessionID string) error
}

// FreshQuotaCatalog is an optional extension of ProfileCatalog that supports bypassing
// local short-TTL quota caches (e.g. for the active profile right after a prompt turn).
type FreshQuotaCatalog interface {
	RefreshQuotaFresh(ctx context.Context, profileName, modelName string) *QuotaSnapshot
}

// ProfileSessionCatalog is an optional extension of ProfileCatalog for querying
// saved sessions scoped to a single profile without scanning other profiles.
type ProfileSessionCatalog interface {
	ListProfileSessions(ctx context.Context, profileName, cwd string, limit int) ([]SessionListItem, error)
}

// DefaultProfileCatalog implements ProfileCatalog and FreshQuotaCatalog using pkg/profile.
type DefaultProfileCatalog struct{}

// ListEnabledProfiles returns enabled profiles sorted by priority descending, then alphabetically.
func (DefaultProfileCatalog) ListEnabledProfiles() ([]string, error) {
	profiles, err := profile.ListEnabled()
	if err != nil {
		return nil, err
	}
	priorities, _ := profile.GetAllPriorities()
	sort.SliceStable(profiles, func(i, j int) bool {
		pi := priorities[profiles[i]]
		pj := priorities[profiles[j]]
		if pi != pj {
			return pi > pj
		}
		return profiles[i] < profiles[j]
	})
	return profiles, nil
}

// ResolveAutoProfile selects the best enabled profile based on remaining quota and priority,
// preferring fresh local quota caches before falling back to network fetches.
func (DefaultProfileCatalog) ResolveAutoProfile(ctx context.Context) (string, error) {
	if best, ok, fastErr := profile.SelectBestProfileFast(15 * time.Minute); fastErr == nil && ok && best != nil {
		return best.ProfileName, nil
	}
	best, err := profile.SelectBestProfileDetailed(ctx)
	if err != nil {
		return "", err
	}
	return best.ProfileName, nil
}

func snapshotFromQuotaDetails(profileName string, details *profile.ModelQuotaDetails, updatedAt time.Time) *QuotaSnapshot {
	snap := QuotaSnapshot{
		Fraction5H:     -1,
		FractionWeekly: -1,
		UpdatedAt:      updatedAt,
	}
	if details != nil {
		snap.Fraction5H = details.Fraction5H
		snap.CompactReset5H = details.CompactReset5H
		snap.FractionWeekly = details.FractionWeekly
		snap.CompactResetWeekly = details.CompactResetWeekly
	}
	if tier, ok := profile.GetCachedTier(profileName, profile.TierCacheTTL); ok {
		snap.Tier = tier
	}
	if email, err := profile.GetCachedEmail(profileName); err == nil {
		snap.Email = email
	}
	return &snap
}

// GetFastQuota reads locally cached quota, tier, and email immediately without network I/O.
func (DefaultProfileCatalog) GetFastQuota(profileName, modelName string) *QuotaSnapshot {
	if profileName == "" || profile.IsAuto(profileName) {
		return nil
	}
	details, updatedAt, ok := profile.GetProfileFullQuotaDetailsFastWithTime(profileName, modelName)
	if !ok {
		details = nil
		updatedAt = time.Time{}
	}
	return snapshotFromQuotaDetails(profileName, details, updatedAt)
}

func refreshQuotaInternal(ctx context.Context, profileName, modelName string, bypassFreshCache bool) *QuotaSnapshot {
	if profileName == "" || profile.IsAuto(profileName) {
		return nil
	}
	var (
		details *profile.ModelQuotaDetails
		err     error
	)
	if bypassFreshCache {
		details, err = profile.GetProfileFullQuotaDetailsForModelFresh(ctx, profileName, modelName)
	} else {
		details, err = profile.GetProfileFullQuotaDetailsForModel(ctx, profileName, modelName)
	}
	if err == nil && details != nil {
		return snapshotFromQuotaDetails(profileName, details, time.Now())
	}
	if fast, updatedAt, ok := profile.GetProfileFullQuotaDetailsFastWithTime(profileName, modelName); ok && fast != nil {
		return snapshotFromQuotaDetails(profileName, fast, updatedAt)
	}
	return snapshotFromQuotaDetails(profileName, nil, time.Time{})
}

// RefreshQuota fetches live quota details for a profile and combines them with cached tier/email.
func (DefaultProfileCatalog) RefreshQuota(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
	return refreshQuotaInternal(ctx, profileName, modelName, false)
}

// RefreshQuotaFresh bypasses the 45s disk cache to fetch live quota details for a profile.
func (DefaultProfileCatalog) RefreshQuotaFresh(ctx context.Context, profileName, modelName string) *QuotaSnapshot {
	return refreshQuotaInternal(ctx, profileName, modelName, true)
}

// ExistsAndEnabled validates that profileName exists and is not disabled.
func (DefaultProfileCatalog) ExistsAndEnabled(profileName string) error {
	if profile.IsAuto(profileName) {
		return nil
	}
	exists, _, err := profile.Exists(profileName)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", profileName)
	}
	if profile.IsDisabled(profileName) {
		return profile.DisabledProfileError(profileName)
	}
	return nil
}

func validateSessionID(raw string) (string, error) {
	sid := strings.TrimSpace(raw)
	if sid == "" || sid == "." || sid == ".." ||
		filepath.Base(sid) != sid || strings.ContainsAny(sid, "/\\\x00") {
		return "", fmt.Errorf("invalid session ID %q", raw)
	}
	return sid, nil
}

// FindProfileForSession locates which enabled profile owns the given conversation/session ID on disk.
func (DefaultProfileCatalog) FindProfileForSession(sessionID string) string {
	sid, err := validateSessionID(sessionID)
	if err != nil {
		return ""
	}
	profiles, err := profile.ListEnabled()
	if err != nil {
		return ""
	}
	for _, p := range profiles {
		dir, err := profile.GetProfileDir(p)
		if err != nil {
			continue
		}
		for _, sub := range []string{
			filepath.Join(".gemini", "antigravity-cli", "brain", sid),
			filepath.Join(".gemini", "antigravity", "brain", sid),
		} {
			if info, statErr := os.Stat(filepath.Join(dir, sub)); statErr == nil && info.IsDir() {
				return p
			}
		}
		for _, sub := range []string{
			filepath.Join(".gemini", "antigravity-cli", "conversations", sid+".db"),
			filepath.Join(".gemini", "antigravity", "conversations", sid+".db"),
		} {
			if info, statErr := os.Stat(filepath.Join(dir, sub)); statErr == nil && !info.IsDir() {
				return p
			}
		}
	}
	return ""
}

// MigrateConversation moves a conversation's brain, DB, annotations, summaries, and history between profiles.
func (DefaultProfileCatalog) MigrateConversation(convID, srcProfile, destProfile string) error {
	return session.MigrateConversation(convID, srcProfile, destProfile)
}

var errSessionCacheNoChange = errors.New("session cache entry not present")

// DeleteEmptySession removes an unused draft conversation's SQLite files, brain directory,
// and cached summary entry for profileName/sessionID without touching real conversations.
func (DefaultProfileCatalog) DeleteEmptySession(profileName, sessionID string) error {
	profileName = strings.TrimSpace(profileName)
	if err := profile.ValidateName(profileName); err != nil {
		return err
	}
	sessionID, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}

	profileDir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return err
	}

	var firstErr error
	roots := []string{
		filepath.Join(".gemini", "antigravity-cli"),
		filepath.Join(".gemini", "antigravity"),
	}
	for _, root := range roots {
		base := filepath.Join(profileDir, root)
		for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
			dbPath := filepath.Join(base, "conversations", sessionID+suffix)
			if err := os.Remove(dbPath); err != nil && !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
		}
		brainPath := filepath.Join(base, "brain", sessionID)
		if err := os.RemoveAll(brainPath); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
		for _, metaPath := range []string{
			filepath.Join(base, "annotations", sessionID+".pbtxt"),
			filepath.Join(base, "presence", sessionID+".lock"),
		} {
			if err := os.Remove(metaPath); err != nil && !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
		}
	}

	cacheKey := profileName + ":" + sessionID
	if err := session.UpdateSessionCache(func(diskCache session.SessionCache) error {
		if _, ok := diskCache[cacheKey]; !ok {
			return errSessionCacheNoChange
		}
		delete(diskCache, cacheKey)
		return nil
	}); err != nil && !errors.Is(err, errSessionCacheNoChange) && firstErr == nil {
		firstErr = err
	}

	return firstErr
}

func listSessionsFiltered(ctx context.Context, profileName, cwd string, limit int) ([]SessionListItem, error) {
	disabled, _ := profile.GetAllDisabled()
	sessions, err := session.ListSessions(ctx, session.SessionFilter{
		Project: cwd,
		Profile: profileName,
		All:     cwd == "",
		Limit:   limit,
	})
	if err != nil {
		return nil, err
	}
	items := make([]SessionListItem, 0, len(sessions))
	for _, s := range sessions {
		if disabled[s.Profile] {
			continue
		}
		itemCwd := s.ProjectPath
		if itemCwd == "" {
			itemCwd = cwd
		}
		var updatedAt string
		if !s.ModTime.IsZero() {
			updatedAt = s.ModTime.UTC().Format(time.RFC3339)
		}
		items = append(items, SessionListItem{
			SessionID: s.ConvID,
			Cwd:       itemCwd,
			Title:     profile.TruncateTitle(s.UserPrompt, 80),
			UpdatedAt: updatedAt,
			Profile:   s.Profile,
		})
	}
	return items, nil
}

// ListAllSessions scans all enabled profiles on disk and returns ACP session/list items matching cwd.
func (DefaultProfileCatalog) ListAllSessions(ctx context.Context, cwd string, limit int) ([]SessionListItem, error) {
	return listSessionsFiltered(ctx, "", cwd, limit)
}

// ListProfileSessions scans only profileName on disk and returns ACP session/list items matching cwd.
func (DefaultProfileCatalog) ListProfileSessions(ctx context.Context, profileName, cwd string, limit int) ([]SessionListItem, error) {
	return listSessionsFiltered(ctx, profileName, cwd, limit)
}

func formatPercent(fraction float64) int {
	pct := int(math.Round(fraction * 100))
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func formatCompactWindowMetric(fraction float64, compactReset string) string {
	s := fmt.Sprintf("%d%%", formatPercent(fraction))
	if r := strings.TrimSpace(compactReset); r != "" && r != "-" {
		s += fmt.Sprintf("(%s)", r)
	}
	return s
}

func formatCompactQuotaBadge(snap *QuotaSnapshot) string {
	if snap == nil {
		return ""
	}
	has5H := snap.Fraction5H >= 0
	hasWeekly := snap.FractionWeekly >= 0
	switch {
	case has5H && hasWeekly:
		return fmt.Sprintf("%s/%s",
			formatCompactWindowMetric(snap.Fraction5H, snap.CompactReset5H),
			formatCompactWindowMetric(snap.FractionWeekly, snap.CompactResetWeekly),
		)
	case has5H:
		return formatCompactWindowMetric(snap.Fraction5H, snap.CompactReset5H)
	case hasWeekly:
		return "W" + formatCompactWindowMetric(snap.FractionWeekly, snap.CompactResetWeekly)
	default:
		return ""
	}
}

func formatProfileLabel(profileName string, snap *QuotaSnapshot) string {
	if badge := formatCompactQuotaBadge(snap); badge != "" {
		return fmt.Sprintf("%s · %s", profileName, badge)
	}
	return profileName
}

func formatQuotaSummaryParts(snap *QuotaSnapshot) []string {
	if snap == nil {
		return nil
	}
	var parts []string
	if snap.Fraction5H >= 0 {
		s := fmt.Sprintf("5h: %d%%", formatPercent(snap.Fraction5H))
		if snap.CompactReset5H != "" && snap.CompactReset5H != "-" {
			s += fmt.Sprintf(" (%s)", snap.CompactReset5H)
		}
		parts = append(parts, s)
	}
	if snap.FractionWeekly >= 0 {
		s := fmt.Sprintf("Wk: %d%%", formatPercent(snap.FractionWeekly))
		if snap.CompactResetWeekly != "" && snap.CompactResetWeekly != "-" {
			s += fmt.Sprintf(" (%s)", snap.CompactResetWeekly)
		}
		parts = append(parts, s)
	}
	return parts
}

func formatProfileDescription(snap *QuotaSnapshot) string {
	if snap == nil {
		return "Quota unavailable"
	}
	parts := formatQuotaSummaryParts(snap)
	hasQuota := len(parts) > 0
	if snap.Tier != "" {
		parts = append(parts, snap.Tier)
	}
	if snap.Email != "" {
		parts = append(parts, snap.Email)
	}
	if !hasQuota {
		parts = append([]string{"Quota pending"}, parts...)
	}
	return strings.Join(parts, " · ")
}

func formatAutoOption(resolvedProfile string, snap *QuotaSnapshot) ConfigSelectOption {
	name := profile.AutoProfileKeyword
	if resolvedProfile != "" {
		if badge := formatCompactQuotaBadge(snap); badge != "" {
			name = fmt.Sprintf("auto → %s · %s", resolvedProfile, badge)
		} else {
			name = fmt.Sprintf("auto → %s", resolvedProfile)
		}
	}

	descParts := []string{"Auto-select best quota profile"}
	if resolvedProfile != "" {
		qParts := formatQuotaSummaryParts(snap)
		if len(qParts) > 0 {
			descParts = append(descParts, strings.Join(qParts, " · "))
		}
	}
	return ConfigSelectOption{
		Value:       profile.AutoProfileKeyword,
		Name:        name,
		Description: strings.Join(descParts, " · "),
	}
}

// BuildProfileConfigOption constructs the ACP select configOption for switching agys profiles.
func BuildProfileConfigOption(selection, resolvedProfile, modelName string, profiles []string, quotas map[string]*QuotaSnapshot) ConfigOption {
	current := selection
	if current == "" {
		current = resolvedProfile
	}
	if current == "" {
		current = profile.AutoProfileKeyword
	}

	var resolvedSnap *QuotaSnapshot
	if resolvedProfile != "" && quotas != nil {
		resolvedSnap = quotas[resolvedProfile]
	}

	options := make([]ConfigSelectOption, 0, len(profiles)+2)
	options = append(options, formatAutoOption(resolvedProfile, resolvedSnap))

	seen := map[string]bool{
		profile.AutoProfileKeyword: true,
	}

	for _, p := range profiles {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		var snap *QuotaSnapshot
		if quotas != nil {
			snap = quotas[p]
		}
		options = append(options, ConfigSelectOption{
			Value:       p,
			Name:        formatProfileLabel(p, snap),
			Description: formatProfileDescription(snap),
		})
	}

	// Guarantee currentValue always exists in options so strict ACP clients never reject it.
	if !seen[current] {
		var snap *QuotaSnapshot
		if quotas != nil {
			snap = quotas[current]
		}
		options = append(options, ConfigSelectOption{
			Value:       current,
			Name:        formatProfileLabel(current, snap),
			Description: formatProfileDescription(snap),
		})
	}

	desc := "Select agys account profile (shows live 5h/weekly quota)"
	if modelName != "" {
		desc = fmt.Sprintf("Select agys account profile (quota for %s)", modelName)
	}

	return ConfigOption{
		ID:           ProfileConfigOptionID,
		Name:         ProfileConfigName,
		Description:  desc,
		Category:     ProfileConfigCategory,
		Type:         "select",
		CurrentValue: current,
		Options:      options,
	}
}

func annotateActiveProfileOption(opt ConfigOption, resolvedProfile, suffix, descPrefix, fallbackDesc string) ConfigOption {
	for i := range opt.Options {
		if opt.Options[i].Value != opt.CurrentValue {
			continue
		}
		if opt.CurrentValue == profile.AutoProfileKeyword && resolvedProfile != "" {
			opt.Options[i].Name = fmt.Sprintf("auto → %s · %s", resolvedProfile, suffix)
		} else {
			opt.Options[i].Name = fmt.Sprintf("%s · %s", opt.CurrentValue, suffix)
		}
		if descPrefix != "" && opt.Options[i].Description != "" {
			opt.Options[i].Description = descPrefix + opt.Options[i].Description
		} else if fallbackDesc != "" {
			opt.Options[i].Description = fallbackDesc
		}
		break
	}
	return opt
}

// markProfileOptionSwitching annotates the active option in opt with a compact ⏳ indicator
// so the user sees the background profile switch is in progress.
func markProfileOptionSwitching(opt ConfigOption, resolvedProfile string) ConfigOption {
	return annotateActiveProfileOption(opt, resolvedProfile, "⏳", "Switching... · ", "Switching profile...")
}

// markProfileOptionFailed annotates the active option in opt with ⚠️ and the switch failure reason.
func markProfileOptionFailed(opt ConfigOption, resolvedProfile string, err error) ConfigOption {
	desc := "Switch failed"
	if err != nil {
		desc = fmt.Sprintf("Switch failed: %v", err)
	}
	return annotateActiveProfileOption(opt, resolvedProfile, "⚠️", "", desc)
}

// markModelOptionSwitching appends " · ⏳" to the active model option inside rawConfigOptions
// without modifying the caller's underlying slice.
func markModelOptionSwitching(rawConfigOptions json.RawMessage) json.RawMessage {
	if len(rawConfigOptions) == 0 || string(rawConfigOptions) == "null" {
		return rawConfigOptions
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(rawConfigOptions, &items); err != nil {
		return rawConfigOptions
	}
	modified := false
	for idx, item := range items {
		id := decodeStringField(item["id"])
		cat := decodeStringField(item["category"])
		if id != "model" && cat != "model" {
			continue
		}
		curVal := decodeStringField(item["currentValue"])
		if curVal == "" {
			continue
		}
		var opts []map[string]json.RawMessage
		if err := json.Unmarshal(item["options"], &opts); err != nil {
			continue
		}
		for oIdx, opt := range opts {
			if decodeStringField(opt["value"]) != curVal {
				continue
			}
			curName := decodeStringField(opt["name"])
			if strings.HasSuffix(curName, "⏳") {
				break
			}
			newName := "⏳"
			if curName != "" {
				newName = curName + " · ⏳"
			}
			if encoded, mErr := json.Marshal(newName); mErr == nil {
				opts[oIdx]["name"] = encoded
				if encodedOpts, oErr := json.Marshal(opts); oErr == nil {
					items[idx]["options"] = encodedOpts
					modified = true
				}
			}
			break
		}
		break
	}
	if !modified {
		return rawConfigOptions
	}
	out, err := json.Marshal(items)
	if err != nil {
		return rawConfigOptions
	}
	return out
}

// BuildAutoApproveConfigOption builds the Agent Options select control for thread-level auto-approval.
func BuildAutoApproveConfigOption(enabled bool) ConfigOption {
	val := "off"
	if enabled {
		val = "on"
	}
	return ConfigOption{
		ID:           AutoApproveConfigOptionID,
		Name:         "Auto-Approve",
		Description:  "Auto-approve tool permission prompts in this thread",
		Category:     AutoApproveConfigCategory,
		Type:         "select",
		CurrentValue: val,
		Options: []ConfigSelectOption{
			{
				Value:       "off",
				Name:        "Off (Follow Mode)",
				Description: "Use active Mode and Zed permission prompts",
			},
			{
				Value:       "on",
				Name:        "On (Approve All)",
				Description: "Automatically approve all tool permission requests in this thread",
			},
		},
	}
}

// BuildQuotaFallbackConfigOption builds the Agent Options select control for automatic quota fallback.
func BuildQuotaFallbackConfigOption(enabled bool) ConfigOption {
	val := "off"
	if enabled {
		val = "on"
	}
	return ConfigOption{
		ID:           QuotaFallbackConfigOptionID,
		Name:         "Quota Fallback",
		Description:  "Automatically switch to another profile with remaining quota if a turn hits a quota/rate limit",
		Category:     QuotaFallbackConfigCategory,
		Type:         "select",
		CurrentValue: val,
		Options: []ConfigSelectOption{
			{
				Value:       "off",
				Name:        "Off",
				Description: "Stay on the selected profile if quota is exhausted",
			},
			{
				Value:       "on",
				Name:        "Auto Switch",
				Description: "Migrate conversation to the highest-quota profile and retry once",
			},
		},
	}
}

// injectProxyConfigOptions appends or replaces proxy-managed config options (Profile + extraOpts)
// inside rawConfigOptions while demoting any backend thought_level option to `_thought_level`.
func injectProxyConfigOptions(rawConfigOptions json.RawMessage, profOpt ConfigOption, extraOpts ...ConfigOption) json.RawMessage {
	managed := make([]ConfigOption, 0, 1+len(extraOpts))
	managed = append(managed, profOpt)
	managed = append(managed, extraOpts...)
	return injectManagedConfigOptions(rawConfigOptions, true, managed...)
}

func injectManagedConfigOptions(rawConfigOptions json.RawMessage, demoteThoughtLevel bool, managedOpts ...ConfigOption) json.RawMessage {
	var items []json.RawMessage
	if len(rawConfigOptions) > 0 && string(rawConfigOptions) != "null" {
		_ = json.Unmarshal(rawConfigOptions, &items)
	}

	stripIDs := map[string]bool{
		ProfileConfigOptionID:       true,
		AutoApproveConfigOptionID:   true,
		QuotaFallbackConfigOptionID: true,
	}
	for _, opt := range managedOpts {
		if opt.ID != "" {
			stripIDs[opt.ID] = true
		}
	}

	demotedCatJSON, _ := json.Marshal(demotedThoughtLevelCategory)
	filtered := make([]json.RawMessage, 0, len(items)+len(managedOpts))
	for _, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) == nil && obj != nil {
			id := decodeStringField(obj["id"])
			cat := decodeStringField(obj["category"])
			if stripIDs[id] {
				continue
			}
			if demoteThoughtLevel && (id == "thought_level" || cat == ProfileConfigCategory) {
				obj["category"] = demotedCatJSON
				if reencoded, mErr := json.Marshal(obj); mErr == nil {
					filtered = append(filtered, reencoded)
					continue
				}
			}
		}
		filtered = append(filtered, item)
	}

	for _, opt := range managedOpts {
		encoded, mErr := json.Marshal(opt)
		if mErr != nil {
			return rawConfigOptions
		}
		filtered = append(filtered, encoded)
	}

	out, err := json.Marshal(filtered)
	if err != nil {
		return rawConfigOptions
	}
	return out
}

// extractModelAndSettings inspects backend configOptions to track the active model, thought level, and mode.
func extractModelAndSettings(rawConfigOptions json.RawMessage) (model, thoughtLevel, mode string) {
	if len(rawConfigOptions) == 0 || string(rawConfigOptions) == "null" {
		return "", "", ""
	}
	var opts []struct {
		ID           string `json:"id"`
		Category     string `json:"category"`
		CurrentValue string `json:"currentValue"`
	}
	if err := json.Unmarshal(rawConfigOptions, &opts); err != nil {
		return "", "", ""
	}
	for _, opt := range opts {
		if opt.ID == ProfileConfigOptionID || opt.ID == AutoApproveConfigOptionID || opt.ID == QuotaFallbackConfigOptionID {
			continue
		}
		switch {
		case opt.ID == "model" || opt.Category == "model":
			model = opt.CurrentValue
		case opt.ID == "thought_level" || opt.Category == "thought_level" || opt.Category == demotedThoughtLevelCategory:
			thoughtLevel = opt.CurrentValue
		case opt.ID == "mode" || opt.Category == "mode":
			mode = opt.CurrentValue
		}
	}
	return model, thoughtLevel, mode
}
