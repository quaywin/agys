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

// QuotaThresholdWeeklyUnactivated is the weekly quota fraction (100%) indicating
// a profile's weekly window has not been activated yet. Unactivated profiles with
// >= QuotaThresholdPreferred (50%) 5h quota are prioritized first so their 7-day
// cycle starts early.
const QuotaThresholdWeeklyUnactivated = 1.0

// QuotaThresholdUsableMin is the minimum quota fraction (2%) required for a
// 5h or weekly window to be considered usable instead of practically exhausted.
const QuotaThresholdUsableMin = 0.02

// Auto-selection cache and wait-budget defaults.
// AutoQuotaCacheFreshTTL aligns with the 60s Herdr quota watcher cadence so active
// profiles are reused without redundant live fetches while keeping scores near real-time.
const (
	AutoQuotaCacheFreshTTL       = 2 * time.Minute
	AutoQuotaWaitBudget          = 2 * time.Second
	AutoQuotaFullTimeout         = 15 * time.Second
	AutoQuotaFallbackCacheMaxAge = 15 * time.Minute
	AutoDeferredRefreshInterval  = 15 * time.Minute
	autoFetchMaxConcurrency      = 20
)

var (
	autoFetchQuotaFn    = FetchQuota
	autoNowFn           = time.Now
	autoQuotaWaitBudget = AutoQuotaWaitBudget
)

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

// IsWeeklyUnactivated reports whether a profile's weekly quota is still at 100%
// (not yet activated) while its 5h quota is healthy (>= 50%).
func IsWeeklyUnactivated(score5H, scoreWeekly float64) bool {
	return scoreWeekly >= QuotaThresholdWeeklyUnactivated-1e-6 && score5H >= QuotaThresholdPreferred-1e-6
}

// isWeeklyUnactivated returns true if the profile's weekly window is still unactivated (100%)
// with healthy (>= 50%) 5h quota.
func isWeeklyUnactivated(p ProfileScore) bool {
	return IsWeeklyUnactivated(p.Score, p.WeeklyScore)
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
// unactivated profiles (weekly quota 100% with 5h >= 50%) are then preferred so
// their 7-day cycle starts early. When both candidates have abundant 5h quota (>= 90%),
// weekly quota is prioritized so that profiles with healthier weekly limits are preferred to run.
func compareProfileScores(a, b ProfileScore, currentDefault string) bool {
	if aUsable, bUsable := hasUsableQuota(a), hasUsableQuota(b); aUsable != bUsable {
		return aUsable
	}
	if aHealthyWk, bHealthyWk := hasHealthyWeeklyQuota(a), hasHealthyWeeklyQuota(b); aHealthyWk != bHealthyWk {
		return aHealthyWk
	}
	if aUnact, bUnact := isWeeklyUnactivated(a), isWeeklyUnactivated(b); aUnact != bUnact {
		return aUnact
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

type autoCandidate struct {
	name          string
	priority      int
	updatedAt     time.Time
	fallbackScore *ProfileScore
}

// isKnownLowWeeklyUntilReset reports whether a cached summary proves the profile's
// Gemini weekly quota is below QuotaThresholdWeeklyMin with every weekly bucket's
// reset timestamp still in the future.
func isKnownLowWeeklyUntilReset(summary *QuotaSummary, now time.Time) bool {
	if summary == nil || !hasGeminiQuotaGroup(summary) {
		return false
	}
	foundWeekly := false
	for i := range summary.Groups {
		g := &summary.Groups[i]
		is3P, isGroupGemini := classifyQuotaGroup(g)
		if is3P {
			continue
		}
		for _, b := range g.Buckets {
			_, isWeekly := classifyQuotaKeyWindow(b.Window, b.DisplayName, b.BucketID)
			if !isWeekly {
				continue
			}
			isGemini := isGroupGemini || IsGeminiModel(strings.ToLower(b.DisplayName)) || IsGeminiModel(strings.ToLower(b.BucketID))
			if !isGemini {
				continue
			}
			foundWeekly = true
			if b.ResetTime.IsZero() || !now.Before(b.ResetTime) {
				return false
			}
			if b.RemainingFraction >= QuotaThresholdWeeklyMin-1e-6 {
				return false
			}
		}
	}
	return foundWeekly
}

func hasHealthyCandidate(scores []ProfileScore) bool {
	for _, s := range scores {
		if s.Active && hasUsableQuota(s) && hasHealthyWeeklyQuota(s) {
			return true
		}
	}
	return false
}

func buildAutoCandidatePlan(targets []string, priorities map[string]int, now time.Time) (fresh []ProfileScore, toFetch []autoCandidate, deferred []autoCandidate) {
	for _, name := range targets {
		prio := priorities[name]
		cand := autoCandidate{
			name:     name,
			priority: prio,
		}

		entry, ok := getCachedQuotaEntryRaw(name, 0)
		if !ok || entry == nil || entry.Summary == nil {
			toFetch = append(toFetch, cand)
			continue
		}

		cand.updatedAt = entry.UpdatedAt
		hasGemini := hasGeminiQuotaGroup(entry.Summary)
		expiredReset := hasExpiredResetWindow(entry.Summary)
		lowWeeklyDefer := isKnownLowWeeklyUntilReset(entry.Summary, now)

		// entry.Summary is freshly unmarshaled per call, so normalizing in place is safe.
		NormalizeQuotaSummary(entry.Summary)
		score := Calculate5HQuotaScore(entry.Summary)
		weeklyScore := CalculateWeeklyQuotaScore(entry.Summary)

		geminiRefTime := entry.UpdatedAt
		if !entry.GeminiUpdatedAt.IsZero() && (geminiRefTime.IsZero() || entry.GeminiUpdatedAt.Before(geminiRefTime)) {
			geminiRefTime = entry.GeminiUpdatedAt
		}

		if hasGemini && !expiredReset && score >= 0 && !geminiRefTime.IsZero() && now.Sub(geminiRefTime) <= AutoQuotaCacheFreshTTL {
			fresh = append(fresh, ProfileScore{
				ProfileName: name,
				Priority:    prio,
				Active:      true,
				Score:       score,
				WeeklyScore: weeklyScore,
			})
			continue
		}

		if hasGemini && score >= 0 && !geminiRefTime.IsZero() && now.Sub(geminiRefTime) <= AutoQuotaFallbackCacheMaxAge {
			fb := ProfileScore{
				ProfileName: name,
				Priority:    prio,
				Active:      true,
				Score:       score,
				WeeklyScore: weeklyScore,
			}
			cand.fallbackScore = &fb
		}

		if lowWeeklyDefer && score >= 0 {
			deferred = append(deferred, cand)
			continue
		}

		toFetch = append(toFetch, cand)
	}

	return fresh, toFetch, deferred
}

func refreshDeferredProfilesAsync(ctx context.Context, deferred []autoCandidate, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	var eligible []autoCandidate
	for _, c := range deferred {
		if c.updatedAt.IsZero() || now.Sub(c.updatedAt) > AutoDeferredRefreshInterval {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return
	}

	maxWorkers := len(eligible)
	if maxWorkers > autoFetchMaxConcurrency {
		maxWorkers = autoFetchMaxConcurrency
	}
	sem := make(chan struct{}, maxWorkers)
	bgCtx, bgCancel := context.WithTimeout(ctx, AutoQuotaFullTimeout)
	var wg sync.WaitGroup
	for _, c := range eligible {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-bgCtx.Done():
				return
			}
			_, _ = autoFetchQuotaFn(bgCtx, name)
		}(c.name)
	}
	go func() {
		wg.Wait()
		bgCancel()
	}()
}

type autoFetchResult struct {
	name  string
	score ProfileScore
}

func fetchAutoCandidatesWithBudget(ctx context.Context, baseResults map[string]ProfileScore, toFetch []autoCandidate) (map[string]ProfileScore, []string, error) {
	results := make(map[string]ProfileScore, len(baseResults)+len(toFetch))
	for k, v := range baseResults {
		results[k] = v
	}
	if len(toFetch) == 0 {
		return results, nil, nil
	}

	maxWorkers := len(toFetch)
	if maxWorkers > autoFetchMaxConcurrency {
		maxWorkers = autoFetchMaxConcurrency
	}
	sem := make(chan struct{}, maxWorkers)

	// Intentionally do not cancel bgCtx on early wait-budget return so slow fetches
	// (such as `agy usage` fallbacks) finish warming disk caches while `agy` launches.
	bgCtx, bgCancel := context.WithTimeout(ctx, AutoQuotaFullTimeout)
	resCh := make(chan autoFetchResult, len(toFetch))
	pending := make(map[string]autoCandidate, len(toFetch))
	var wg sync.WaitGroup

	for _, c := range toFetch {
		pending[c.name] = c
		wg.Add(1)
		go func(cand autoCandidate) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-bgCtx.Done():
				resCh <- autoFetchResult{
					name: cand.name,
					score: ProfileScore{
						ProfileName: cand.name,
						Priority:    cand.priority,
						Active:      false,
						Error:       bgCtx.Err().Error(),
						Score:       -1.0,
						WeeklyScore: -1.0,
					},
				}
				return
			}

			summary, err := autoFetchQuotaFn(bgCtx, cand.name)
			if err != nil {
				resCh <- autoFetchResult{
					name: cand.name,
					score: ProfileScore{
						ProfileName: cand.name,
						Priority:    cand.priority,
						Active:      false,
						Error:       err.Error(),
						Score:       -1.0,
						WeeklyScore: -1.0,
					},
				}
				return
			}
			resCh <- autoFetchResult{
				name: cand.name,
				score: ProfileScore{
					ProfileName: cand.name,
					Priority:    cand.priority,
					Active:      true,
					Score:       Calculate5HQuotaScore(summary),
					WeeklyScore: CalculateWeeklyQuotaScore(summary),
				},
			}
		}(c)
	}

	go func() {
		wg.Wait()
		bgCancel()
	}()

	var errorMsgs []string
	recordResult := func(r autoFetchResult) {
		delete(pending, r.name)
		if r.score.Active && r.score.Score >= 0 {
			results[r.name] = r.score
		} else if !r.score.Active {
			errorMsgs = append(errorMsgs, fmt.Sprintf("%s: %s", r.name, r.score.Error))
		} else {
			errorMsgs = append(errorMsgs, fmt.Sprintf("%s: no 5h quota info", r.name))
		}
	}

	budgetTimer := time.NewTimer(autoQuotaWaitBudget)
	defer budgetTimer.Stop()
	budgetExpired := false

	for len(pending) > 0 {
		if budgetExpired {
			var current []ProfileScore
			for _, s := range results {
				current = append(current, s)
			}
			if hasHealthyCandidate(current) {
				// Include recent fallback caches (<= AutoQuotaFallbackCacheMaxAge) for still-pending
				// profiles so they are not skipped unfairly when narrowly missing the wait budget.
				for name, cand := range pending {
					if cand.fallbackScore != nil {
						results[name] = *cand.fallbackScore
					}
				}
				return results, errorMsgs, nil
			}
		}

		if !budgetExpired {
			select {
			case r := <-resCh:
				recordResult(r)
			case <-budgetTimer.C:
				budgetExpired = true
				// Drain any results that arrived right as the budget timer fired.
			drainLoop:
				for len(pending) > 0 {
					select {
					case r := <-resCh:
						recordResult(r)
					default:
						break drainLoop
					}
				}
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		} else {
			select {
			case r := <-resCh:
				recordResult(r)
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
	}

	return results, errorMsgs, nil
}

// SelectBestProfileFilteredDetailed selects the best profile (filtered by filterFn if provided)
// using Priority, 5h, and Weekly Quota rules.
// Per-profile caches newer than AutoQuotaCacheFreshTTL (aligned with the Herdr watcher) are reused
// immediately; stale profiles whose weekly quota is still < 20% before a future reset are deferred
// to background refresh unless no other healthy candidate exists; remaining stale profiles are fetched
// in parallel with a short wait budget (AutoQuotaWaitBudget) while letting slow refreshes finish
// warming the disk cache in the background.
func SelectBestProfileFilteredDetailed(ctx context.Context, filterFn func(profileName string) bool) (*ProfileScore, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	targets, priorities, err := resolveAutoCandidateTargets(filterFn)
	if err != nil {
		return nil, err
	}

	now := autoNowFn()
	fresh, toFetch, deferred := buildAutoCandidatePlan(targets, priorities, now)
	baseResults := make(map[string]ProfileScore, len(fresh))
	for _, s := range fresh {
		baseResults[s.ProfileName] = s
	}

	// Fast path: every non-deferred profile already has a fresh cache (< AutoQuotaCacheFreshTTL)
	// and at least one fresh candidate is healthy.
	if len(toFetch) == 0 && hasHealthyCandidate(fresh) {
		refreshDeferredProfilesAsync(ctx, deferred, now)
		currentDefault, _ := GetCurrent()
		return selectWinningProfileScore(fresh, currentDefault), nil
	}

	// If no non-deferred profiles need fetching (or all healthy options may be missing),
	// promote deferred low-weekly profiles into the live fetch set.
	deferredPromoted := false
	if len(toFetch) == 0 && len(deferred) > 0 {
		toFetch = deferred
		deferred = nil
		deferredPromoted = true
	}

	results, errorMsgs, fetchErr := fetchAutoCandidatesWithBudget(ctx, baseResults, toFetch)
	if fetchErr != nil {
		return nil, fetchErr
	}

	validScores := make([]ProfileScore, 0, len(results))
	for _, s := range results {
		validScores = append(validScores, s)
	}

	// If no healthy candidate exists yet and some low-weekly profiles were deferred, fetch them now
	// so fallback selection uses fresh data instead of stale assumptions.
	if !deferredPromoted && len(deferred) > 0 && !hasHealthyCandidate(validScores) {
		moreResults, moreErrors, moreErr := fetchAutoCandidatesWithBudget(ctx, results, deferred)
		if moreErr != nil {
			return nil, moreErr
		}
		results = moreResults
		errorMsgs = append(errorMsgs, moreErrors...)
		validScores = validScores[:0]
		for _, s := range results {
			validScores = append(validScores, s)
		}
		deferred = nil
	}

	if len(deferred) > 0 {
		refreshDeferredProfilesAsync(ctx, deferred, now)
	}

	if len(validScores) == 0 {
		if len(errorMsgs) > 0 {
			return nil, fmt.Errorf("failed to retrieve quota for profiles: %s", strings.Join(errorMsgs, "; "))
		}
		return nil, fmt.Errorf("no active profiles with valid 5h quota information found")
	}

	currentDefault, _ := GetCurrent()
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

	// 0.5. Prioritize unactivated profiles (weekly quota == 100% with 5h >= 50%)
	// so their 7-day weekly reset window starts ticking early.
	var unactivated []ProfileScore
	for _, s := range candidatesPool {
		if isWeeklyUnactivated(s) {
			unactivated = append(unactivated, s)
		}
	}
	if len(unactivated) > 0 {
		candidatesPool = unactivated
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
