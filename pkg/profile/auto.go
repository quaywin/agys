package profile

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// AutoProfileKeyword is the reserved keyword for automatic profile selection.
const AutoProfileKeyword = "auto"

// QuotaThresholdPreferred is the quota percentage threshold (50%) above which high-priority profiles are favored.
const QuotaThresholdPreferred = 0.50

// QuotaThresholdAbundant is the quota percentage threshold (90%) above which 5h quota is considered abundant.
// When candidate profiles both have >= 90% 5h quota, weekly quota is prioritized to avoid exhausting weekly limits.
const QuotaThresholdAbundant = 0.90

// QuotaThresholdWeeklyMin is the minimum weekly quota fraction (20%) required before
// a profile is skipped in favor of profiles with healthier weekly quota.
// When all usable profiles are below this threshold, auto-selection falls back to them.
const QuotaThresholdWeeklyMin = 0.20

// QuotaThresholdUsableMin is the minimum quota fraction (2%) required for a
// 5h or weekly window to be considered usable instead of practically exhausted.
const QuotaThresholdUsableMin = 0.02

// IsAuto checks if a profile name corresponds to the auto profile keyword.
func IsAuto(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), AutoProfileKeyword)
}

// Calculate5HQuotaScore extracts the highest remaining 5-hour quota fraction for Gemini models from a QuotaSummary.
// It prioritizes Gemini model groups over non-Gemini model groups (e.g. Claude/GPT models),
// falling back to Gemini weekly quota before ever considering 3P/Claude buckets.
// Returns -1.0 if no valid quota bucket is found.
func Calculate5HQuotaScore(summary *QuotaSummary) float64 {
	if summary == nil || len(summary.Groups) == 0 {
		return -1.0
	}

	bestGemini5H := -1.0
	bestGeminiFallback := -1.0
	bestAny5H := -1.0
	bestAnyFallback := -1.0

	for i := range summary.Groups {
		group := &summary.Groups[i]
		is3P, isGroupGemini := classifyQuotaGroup(group)
		gName := strings.ToLower(strings.TrimSpace(group.DisplayName))
		gDesc := strings.ToLower(strings.TrimSpace(group.Description))

		for _, bucket := range group.Buckets {
			is5H, _ := classifyQuotaKeyWindow(bucket.Window, bucket.DisplayName, bucket.BucketID)
			d := strings.ToLower(strings.TrimSpace(bucket.DisplayName))
			b := strings.ToLower(strings.TrimSpace(bucket.BucketID))
			isGemini := !is3P && (isGroupGemini || IsGeminiModel(gName) || IsGeminiModel(gDesc) || IsGeminiModel(d) || IsGeminiModel(b))
			// Fractions are consumed as stored: summaries from GetCachedQuota
			// are pre-normalized, and live fetches are trusted as-is.

			if is5H {
				if bucket.RemainingFraction > bestAny5H {
					bestAny5H = bucket.RemainingFraction
				}
				if isGemini && bucket.RemainingFraction > bestGemini5H {
					bestGemini5H = bucket.RemainingFraction
				}
			} else {
				if bucket.RemainingFraction > bestAnyFallback {
					bestAnyFallback = bucket.RemainingFraction
				}
				if isGemini && bucket.RemainingFraction > bestGeminiFallback {
					bestGeminiFallback = bucket.RemainingFraction
				}
			}
		}
	}

	if bestGemini5H >= 0 {
		return bestGemini5H
	}
	if bestGeminiFallback >= 0 {
		return bestGeminiFallback
	}
	if bestAny5H >= 0 {
		return bestAny5H
	}
	return bestAnyFallback
}

// CalculateWeeklyQuotaScore extracts the highest remaining weekly quota fraction for Gemini models from a QuotaSummary.
// It prioritizes Gemini model groups over non-Gemini model groups (e.g. Claude/GPT models).
// Returns -1.0 if no valid weekly quota bucket is found.
func CalculateWeeklyQuotaScore(summary *QuotaSummary) float64 {
	if summary == nil || len(summary.Groups) == 0 {
		return -1.0
	}

	bestGeminiFraction := -1.0
	bestAnyFraction := -1.0

	for i := range summary.Groups {
		group := &summary.Groups[i]
		is3P, isGroupGemini := classifyQuotaGroup(group)
		gName := strings.ToLower(strings.TrimSpace(group.DisplayName))
		gDesc := strings.ToLower(strings.TrimSpace(group.Description))

		for _, bucket := range group.Buckets {
			_, isWeekly := classifyQuotaKeyWindow(bucket.Window, bucket.DisplayName, bucket.BucketID)
			if isWeekly {
				d := strings.ToLower(strings.TrimSpace(bucket.DisplayName))
				b := strings.ToLower(strings.TrimSpace(bucket.BucketID))
				isGemini := !is3P && (isGroupGemini || IsGeminiModel(gName) || IsGeminiModel(gDesc) || IsGeminiModel(d) || IsGeminiModel(b))

				if bucket.RemainingFraction > bestAnyFraction {
					bestAnyFraction = bucket.RemainingFraction
				}
				if isGemini && bucket.RemainingFraction > bestGeminiFraction {
					bestGeminiFraction = bucket.RemainingFraction
				}
			}
		}
	}

	if bestGeminiFraction >= 0 {
		return bestGeminiFraction
	}
	return bestAnyFraction
}

// ProfileScore holds quota scoring results for a profile.
type ProfileScore struct {
	ProfileName string
	Priority    int
	Score       float64 // 5-hour quota remaining fraction (0.0 - 1.0, or -1.0 if unavailable)
	WeeklyScore float64 // Weekly quota remaining fraction (0.0 - 1.0, or -1.0 if unavailable)
	Active      bool
	Error       string
}

// isQuotaAbundant returns true if quota fraction is at or above the abundant threshold (90%).
func isQuotaAbundant(fraction float64) bool {
	return fraction >= QuotaThresholdAbundant-1e-6
}

// hasUsableQuota returns true if the profile still has usable (> 2%) 5h and weekly quota.
func hasUsableQuota(p ProfileScore) bool {
	if p.Score <= QuotaThresholdUsableMin {
		return false
	}
	if p.WeeklyScore >= 0 && p.WeeklyScore <= QuotaThresholdUsableMin {
		return false
	}
	return true
}

// hasHealthyWeeklyQuota returns true if weekly quota is >= 20% (or not reported separately).
func hasHealthyWeeklyQuota(p ProfileScore) bool {
	return p.WeeklyScore < 0 || p.WeeklyScore >= QuotaThresholdWeeklyMin-1e-6
}

// effectiveWeeklyScore returns the weekly quota fraction if available,
// falling back to the 5h quota fraction if no weekly bucket was reported.
func effectiveWeeklyScore(p ProfileScore) float64 {
	if p.WeeklyScore >= 0 {
		return p.WeeklyScore
	}
	return p.Score
}

// compareProfileScores determines if candidate a should be ranked before candidate b.
// Profiles with usable quota and weekly quota >= 20% are prioritized first;
// when both candidates have abundant 5h quota (>= 90%), weekly quota is prioritized
// so that profiles with healthier weekly limits are preferred to run.
func compareProfileScores(a, b ProfileScore, currentDefault string) bool {
	if aUsable, bUsable := hasUsableQuota(a), hasUsableQuota(b); aUsable != bUsable {
		return aUsable
	}
	if aHealthyWk, bHealthyWk := hasHealthyWeeklyQuota(a), hasHealthyWeeklyQuota(b); aHealthyWk != bHealthyWk {
		return aHealthyWk
	}

	aAbundant := isQuotaAbundant(a.Score)
	bAbundant := isQuotaAbundant(b.Score)

	// Case 1: Both candidates have abundant 5h quota (>= 90%)
	if aAbundant && bAbundant {
		aW := effectiveWeeklyScore(a)
		bW := effectiveWeeklyScore(b)
		if aW != bW {
			return aW > bW
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.ProfileName == currentDefault && b.ProfileName != currentDefault {
			return true
		}
		if b.ProfileName == currentDefault && a.ProfileName != currentDefault {
			return false
		}
		return a.ProfileName < b.ProfileName
	}

	// Case 2: One candidate is abundant (>= 90%) and the other is not (< 90%)
	if aAbundant != bAbundant {
		return aAbundant
	}

	// Case 3: Neither candidate is abundant (< 90%) - prioritize 5h quota
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	aW := effectiveWeeklyScore(a)
	bW := effectiveWeeklyScore(b)
	if aW != bW {
		return aW > bW
	}
	if a.ProfileName == currentDefault && b.ProfileName != currentDefault {
		return true
	}
	if b.ProfileName == currentDefault && a.ProfileName != currentDefault {
		return false
	}
	return a.ProfileName < b.ProfileName
}

// SelectBestProfile queries all available profiles in parallel and selects the profile based on Priority, 5h and Weekly Quota logic.
func SelectBestProfile(ctx context.Context) (string, float64, error) {
	return SelectBestProfileFiltered(ctx, nil)
}

// SelectBestProfileFiltered queries available profiles (filtered by filterFn if provided) in parallel and selects the profile based on Priority, 5h and Weekly Quota logic.
func SelectBestProfileFiltered(ctx context.Context, filterFn func(profileName string) bool) (string, float64, error) {
	winner, err := SelectBestProfileFilteredDetailed(ctx, filterFn)
	if err != nil {
		return "", -1, err
	}
	return winner.ProfileName, winner.Score, nil
}

// SelectBestProfileDetailed queries all available profiles in parallel and returns the winning ProfileScore with detailed 5h and Weekly quota scores.
func SelectBestProfileDetailed(ctx context.Context) (*ProfileScore, error) {
	return SelectBestProfileFilteredDetailed(ctx, nil)
}

func resolveAutoCandidateTargets(filterFn func(profileName string) bool) ([]string, map[string]int, error) {
	profiles, err := List()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list profiles: %w", err)
	}

	if len(profiles) == 0 {
		return nil, nil, fmt.Errorf("no profiles found. Create one with `agys add <profile_name>`")
	}

	// Filter out disabled profiles, reserved keywords, and apply custom filter function if provided
	disabledMap, _ := GetAllDisabled()
	var enabledProfiles []string
	var candidateProfiles []string
	for _, p := range profiles {
		if IsAuto(p) || disabledMap[p] {
			continue
		}
		enabledProfiles = append(enabledProfiles, p)
		if filterFn == nil || filterFn(p) {
			candidateProfiles = append(candidateProfiles, p)
		}
	}

	if len(enabledProfiles) == 0 {
		return nil, nil, fmt.Errorf("all profiles are disabled. Enable one with `agys enable <profile_name>`")
	}

	// Fallback to all enabled non-auto profiles if custom filter matches no candidates
	if len(candidateProfiles) == 0 && filterFn != nil {
		candidateProfiles = append(candidateProfiles, enabledProfiles...)
	}

	if len(candidateProfiles) == 0 {
		return nil, nil, fmt.Errorf("no valid profiles available for auto-selection")
	}

	// Filter candidate profiles: prefer configured profiles with valid tokens on disk
	var configuredCandidates []string
	var unconfiguredCandidates []string
	for _, p := range candidateProfiles {
		if HasProfileToken(p) {
			configuredCandidates = append(configuredCandidates, p)
		} else {
			unconfiguredCandidates = append(unconfiguredCandidates, p)
		}
	}

	targets := configuredCandidates
	if len(targets) == 0 {
		targets = unconfiguredCandidates
	}

	priorities, _ := GetAllPriorities()
	return targets, priorities, nil
}

// SelectBestProfileFast selects the best profile purely from local disk quota caches (0ms network I/O).
// Returns (nil, false, nil) if no profile has cached quota newer than maxCacheAge.
func SelectBestProfileFast(maxCacheAge time.Duration) (*ProfileScore, bool, error) {
	targets, priorities, err := resolveAutoCandidateTargets(nil)
	if err != nil {
		return nil, false, err
	}

	var validScores []ProfileScore
	for _, name := range targets {
		summary, ok := GetCachedQuota(name, maxCacheAge)
		if !ok || summary == nil {
			continue
		}
		score := Calculate5HQuotaScore(summary)
		if score < 0 {
			continue
		}
		validScores = append(validScores, ProfileScore{
			ProfileName: name,
			Priority:    priorities[name],
			Active:      true,
			Score:       score,
			WeeklyScore: CalculateWeeklyQuotaScore(summary),
		})
	}

	if len(validScores) == 0 {
		return nil, false, nil
	}

	currentDefault, _ := GetCurrent()
	return selectWinningProfileScore(validScores, currentDefault), true, nil
}

// SelectBestProfileFilteredDetailed queries available profiles (filtered by filterFn if provided) in parallel and returns the winning ProfileScore with detailed 5h and Weekly quota scores.
func SelectBestProfileFilteredDetailed(ctx context.Context, filterFn func(profileName string) bool) (*ProfileScore, error) {
	targets, priorities, err := resolveAutoCandidateTargets(filterFn)
	if err != nil {
		return nil, err
	}

	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	maxWorkers := 6
	if maxWorkers > len(targets) {
		maxWorkers = len(targets)
	}
	semaphore := make(chan struct{}, maxWorkers)

	var wg sync.WaitGroup
	scores := make([]ProfileScore, len(targets))

	for i, pName := range targets {
		wg.Add(1)
		go func(index int, name string) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			prio := priorities[name]
			summary, err := FetchQuota(fetchCtx, name)
			if err != nil {
				scores[index] = ProfileScore{
					ProfileName: name,
					Priority:    prio,
					Active:      false,
					Error:       err.Error(),
					Score:       -1.0,
					WeeklyScore: -1.0,
				}
			} else {
				score := Calculate5HQuotaScore(summary)
				weeklyScore := CalculateWeeklyQuotaScore(summary)
				scores[index] = ProfileScore{
					ProfileName: name,
					Priority:    prio,
					Active:      true,
					Score:       score,
					WeeklyScore: weeklyScore,
				}
			}
		}(i, pName)
	}

	wg.Wait()

	currentDefault, _ := GetCurrent()

	var validScores []ProfileScore
	var errorMsgs []string

	for _, s := range scores {
		if s.Active && s.Score >= 0 {
			validScores = append(validScores, s)
		} else if !s.Active {
			errorMsgs = append(errorMsgs, fmt.Sprintf("%s: %s", s.ProfileName, s.Error))
		} else {
			errorMsgs = append(errorMsgs, fmt.Sprintf("%s: no 5h quota info", s.ProfileName))
		}
	}

	if len(validScores) == 0 {
		if len(errorMsgs) > 0 {
			return nil, fmt.Errorf("failed to retrieve quota for profiles: %s", strings.Join(errorMsgs, "; "))
		}
		return nil, fmt.Errorf("no active profiles with valid 5h quota information found")
	}

	return selectWinningProfileScore(validScores, currentDefault), nil
}

func selectWinningProfileScore(validScores []ProfileScore, currentDefault string) *ProfileScore {
	// 0. Prefer profiles with non-exhausted 5h & weekly quota, and skip profiles
	// with weekly quota < 20% unless all usable profiles are below 20%.
	var usable []ProfileScore
	for _, s := range validScores {
		if hasUsableQuota(s) {
			usable = append(usable, s)
		}
	}
	pool := validScores
	if len(usable) > 0 {
		pool = usable
	}

	var healthyWeekly []ProfileScore
	for _, s := range pool {
		if hasHealthyWeeklyQuota(s) {
			healthyWeekly = append(healthyWeekly, s)
		}
	}
	candidatesPool := pool
	if len(healthyWeekly) > 0 {
		candidatesPool = healthyWeekly
	}

	// 1. Group eligible profiles by Priority tier
	priorityMap := make(map[int][]ProfileScore)
	var priorityTiers []int
	for _, s := range candidatesPool {
		if _, exists := priorityMap[s.Priority]; !exists {
			priorityTiers = append(priorityTiers, s.Priority)
		}
		priorityMap[s.Priority] = append(priorityMap[s.Priority], s)
	}

	// Sort priority tiers descending
	sort.Sort(sort.Reverse(sort.IntSlice(priorityTiers)))

	// 2. Look for high-priority tiers with quota >= 50% (QuotaThresholdPreferred)
	for _, tier := range priorityTiers {
		candidates := priorityMap[tier]
		var healthyCandidates []ProfileScore
		for _, c := range candidates {
			if c.Score >= QuotaThresholdPreferred {
				healthyCandidates = append(healthyCandidates, c)
			}
		}

		if len(healthyCandidates) > 0 {
			// Sort healthy candidates within tier:
			// If both candidates have abundant 5h quota (>= 90%), prioritize weekly quota
			// Otherwise prioritize 5h quota.
			sort.SliceStable(healthyCandidates, func(i, j int) bool {
				return compareProfileScores(healthyCandidates[i], healthyCandidates[j], currentDefault)
			})
			winner := healthyCandidates[0]
			return &winner
		}
	}

	// 3. Fallback: If no profile has >= 50% quota, pick the profile with highest quota overall
	sort.SliceStable(candidatesPool, func(i, j int) bool {
		if aUsable, bUsable := hasUsableQuota(candidatesPool[i]), hasUsableQuota(candidatesPool[j]); aUsable != bUsable {
			return aUsable
		}
		if aHealthyWk, bHealthyWk := hasHealthyWeeklyQuota(candidatesPool[i]), hasHealthyWeeklyQuota(candidatesPool[j]); aHealthyWk != bHealthyWk {
			return aHealthyWk
		}
		if candidatesPool[i].Score != candidatesPool[j].Score {
			return candidatesPool[i].Score > candidatesPool[j].Score
		}
		iW := effectiveWeeklyScore(candidatesPool[i])
		jW := effectiveWeeklyScore(candidatesPool[j])
		if iW != jW {
			return iW > jW
		}
		if candidatesPool[i].Priority != candidatesPool[j].Priority {
			return candidatesPool[i].Priority > candidatesPool[j].Priority
		}
		if candidatesPool[i].ProfileName == currentDefault {
			return true
		}
		if candidatesPool[j].ProfileName == currentDefault {
			return false
		}
		return candidatesPool[i].ProfileName < candidatesPool[j].ProfileName
	})

	winner := candidatesPool[0]
	return &winner
}

// FormatAutoSelectedMessage formats the stderr status notice when auto-selecting a profile.
func FormatAutoSelectedMessage(label string, best *ProfileScore) string {
	if best == nil {
		return ""
	}
	if label == "" {
		label = "profile"
	}
	scoreStr := fmt.Sprintf("%.1f%%", best.Score*100)
	if best.Score < 0 {
		scoreStr = "N/A"
	}
	var weeklyStr string
	if best.WeeklyScore >= 0 {
		weeklyStr = fmt.Sprintf(", weekly: %.1f%%", best.WeeklyScore*100)
	}
	return fmt.Sprintf("[agys] Auto-selected %s %q (5h Gemini quota: %s%s)", label, best.ProfileName, scoreStr, weeklyStr)
}
