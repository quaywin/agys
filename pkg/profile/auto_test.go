package profile

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsAuto(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"auto", true},
		{"AUTO", true},
		{"Auto", true},
		{" auto ", true},
		{"work", false},
		{"autobahn", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAuto(tt.name); got != tt.want {
				t.Errorf("IsAuto(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestCalculate5HQuotaScore(t *testing.T) {
	t.Run("nil summary", func(t *testing.T) {
		if score := Calculate5HQuotaScore(nil); score != -1.0 {
			t.Errorf("expected -1.0, got %f", score)
		}
	})

	t.Run("empty groups", func(t *testing.T) {
		summary := &QuotaSummary{Groups: []QuotaGroup{}}
		if score := Calculate5HQuotaScore(summary); score != -1.0 {
			t.Errorf("expected -1.0, got %f", score)
		}
	})

	t.Run("valid 5h window bucket", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini 1.5 Pro",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 0.85},
						{Window: "weekly", RemainingFraction: 0.99},
					},
				},
				{
					DisplayName: "Gemini 2.0 Flash",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 0.95},
						{Window: "weekly", RemainingFraction: 0.50},
					},
				},
			},
		}

		score := Calculate5HQuotaScore(summary)
		if score != 0.95 {
			t.Errorf("expected max 5h score 0.95, got %f", score)
		}
	})

	t.Run("prioritize Gemini group over Claude/GPT group", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 0.854},
						{Window: "weekly", RemainingFraction: 0.971},
					},
				},
				{
					DisplayName: "Claude and GPT models",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 1.0},
						{Window: "weekly", RemainingFraction: 0.644},
					},
				},
			},
		}

		score := Calculate5HQuotaScore(summary)
		if score != 0.854 {
			t.Errorf("expected Gemini 5h score 0.854, got %f", score)
		}
	})

	t.Run("fallback to weekly quota when no 5h window buckets", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini 1.5 Pro",
					Buckets: []QuotaBucket{
						{Window: "daily", RemainingFraction: 0.85},
						{Window: "weekly", RemainingFraction: 0.99},
					},
				},
			},
		}

		score := Calculate5HQuotaScore(summary)
		if score != 0.99 {
			t.Errorf("expected fallback Gemini weekly score 0.99, got %f", score)
		}
	})

	t.Run("fallback to Gemini weekly before 3P 5h when Gemini has no 5h bucket", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Description: "Models within this group: Gemini 3.8 Flash",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 1.0},
					},
				},
				{
					DisplayName: "Claude and GPT models",
					Description: "Models within this group: Claude Sonnet 4.6",
					Buckets: []QuotaBucket{
						{BucketID: "3p-5h", Window: "5h", RemainingFraction: 0.20},
						{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 0.30},
					},
				},
			},
		}

		score := Calculate5HQuotaScore(summary)
		if score != 1.0 {
			t.Errorf("expected Gemini weekly fallback score 1.0 instead of Claude 3p-5h 0.20, got %f", score)
		}
	})

	t.Run("empty buckets across all groups", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini 1.5 Pro",
					Buckets:     []QuotaBucket{},
				},
			},
		}

		score := Calculate5HQuotaScore(summary)
		if score != -1.0 {
			t.Errorf("expected -1.0, got %f", score)
		}
	})
}

func TestPrioritySelectionAlgorithm(t *testing.T) {
	// Test candidate ranking logic
	scores := []ProfileScore{
		{ProfileName: "work", Priority: 10, Score: 0.80, Active: true},
		{ProfileName: "personal", Priority: 5, Score: 0.90, Active: true},
	}

	// Priority 10 profile has >= 50% quota (0.80 >= 0.50), so work should be selected
	// despite personal having higher quota (0.90)
	var winner ProfileScore
	if scores[0].Priority > scores[1].Priority && scores[0].Score >= QuotaThresholdPreferred {
		winner = scores[0]
	} else {
		winner = scores[1]
	}
	if winner.ProfileName != "work" {
		t.Errorf("expected winner work, got %s", winner.ProfileName)
	}

	// Test when high priority profile drops below 50%
	scores2 := []ProfileScore{
		{ProfileName: "work", Priority: 10, Score: 0.40, Active: true},
		{ProfileName: "personal", Priority: 5, Score: 0.75, Active: true},
	}
	// work has 40% (< 50%), personal has 75% (>= 50%), so personal should be selected
	if scores2[0].Score < QuotaThresholdPreferred && scores2[1].Score >= QuotaThresholdPreferred {
		winner = scores2[1]
	} else {
		winner = scores2[0]
	}
	if winner.ProfileName != "personal" {
		t.Errorf("expected winner personal, got %s", winner.ProfileName)
	}
}

func TestHasProfileToken(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	pDir, err := Create("profile-with-token")
	if err != nil {
		t.Fatalf("Create profile failed: %v", err)
	}

	_, err = Create("profile-empty")
	if err != nil {
		t.Fatalf("Create profile failed: %v", err)
	}

	// Before token write: both should be false
	if HasProfileToken("profile-with-token") {
		t.Errorf("expected profile-with-token to be false before token write")
	}
	if HasProfileToken("profile-empty") {
		t.Errorf("expected profile-empty to be false")
	}

	// Write mock token to profile-with-token
	tokenFile := filepath.Join(pDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(tokenFile), 0700)
	_ = os.WriteFile(tokenFile, []byte(`{"token":{"access_token":"valid"}}`), 0600)

	if !HasProfileToken("profile-with-token") {
		t.Errorf("expected profile-with-token to be true after token write")
	}
	if HasProfileToken("profile-empty") {
		t.Errorf("expected profile-empty to still be false")
	}
}

func TestCalculateWeeklyQuotaScore(t *testing.T) {
	t.Run("nil summary", func(t *testing.T) {
		if score := CalculateWeeklyQuotaScore(nil); score != -1.0 {
			t.Errorf("expected -1.0, got %f", score)
		}
	})

	t.Run("empty groups", func(t *testing.T) {
		summary := &QuotaSummary{Groups: []QuotaGroup{}}
		if score := CalculateWeeklyQuotaScore(summary); score != -1.0 {
			t.Errorf("expected -1.0, got %f", score)
		}
	})

	t.Run("valid weekly window bucket", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini 2.5 Flash",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 0.95},
						{Window: "weekly", RemainingFraction: 0.88},
					},
				},
			},
		}

		score := CalculateWeeklyQuotaScore(summary)
		if score != 0.88 {
			t.Errorf("expected weekly score 0.88, got %f", score)
		}
	})

	t.Run("prioritize Gemini weekly over Claude/GPT weekly", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 0.90},
						{Window: "weekly", RemainingFraction: 0.75},
					},
				},
				{
					DisplayName: "Claude and GPT models",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 1.0},
						{Window: "weekly", RemainingFraction: 0.99},
					},
				},
			},
		}

		score := CalculateWeeklyQuotaScore(summary)
		if score != 0.75 {
			t.Errorf("expected Gemini weekly score 0.75, got %f", score)
		}
	})

	t.Run("fallback to any weekly bucket when no Gemini group", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Other AI Models",
					Buckets: []QuotaBucket{
						{Window: "weekly", RemainingFraction: 0.82},
					},
				},
			},
		}

		score := CalculateWeeklyQuotaScore(summary)
		if score != 0.82 {
			t.Errorf("expected fallback weekly score 0.82, got %f", score)
		}
	})

	t.Run("no weekly bucket returns -1.0", func(t *testing.T) {
		summary := &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{Window: "5h", RemainingFraction: 0.90},
					},
				},
			},
		}

		score := CalculateWeeklyQuotaScore(summary)
		if score != -1.0 {
			t.Errorf("expected -1.0, got %f", score)
		}
	})
}

func TestCompareProfileScores(t *testing.T) {
	t.Run("both 5h >= 90%: prioritize higher weekly quota", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "prof1", Score: 0.98, WeeklyScore: 0.30}
		p2 := ProfileScore{ProfileName: "prof2", Score: 0.92, WeeklyScore: 0.85}

		// prof2 has lower 5h (92% vs 98%) but higher weekly (85% vs 30%).
		// Because both are >= 90%, prof2 should be preferred over prof1.
		if !compareProfileScores(p2, p1, "") {
			t.Errorf("expected prof2 (weekly 85%%) to beat prof1 (weekly 30%%) when both 5h >= 90%%")
		}
		if compareProfileScores(p1, p2, "") {
			t.Errorf("expected prof1 NOT to beat prof2")
		}
	})

	t.Run("both 5h >= 90% and weekly equal: tie-break by higher 5h quota", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "prof1", Score: 0.98, WeeklyScore: 0.80}
		p2 := ProfileScore{ProfileName: "prof2", Score: 0.92, WeeklyScore: 0.80}

		if !compareProfileScores(p1, p2, "") {
			t.Errorf("expected prof1 (5h 98%%) to beat prof2 (5h 92%%) when weekly is equal")
		}
		if compareProfileScores(p2, p1, "") {
			t.Errorf("expected prof2 NOT to beat prof1")
		}
	})

	t.Run("one 5h >= 90% and one < 90%: profile with 5h >= 90% wins", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "prof1", Score: 0.92, WeeklyScore: 0.20}
		p2 := ProfileScore{ProfileName: "prof2", Score: 0.85, WeeklyScore: 0.95}

		// prof1 has 5h >= 90%, prof2 has 5h < 90%.
		// prof1 should win even though prof2 has higher weekly quota.
		if !compareProfileScores(p1, p2, "") {
			t.Errorf("expected prof1 (5h 92%% >= 90%%) to beat prof2 (5h 85%% < 90%%)")
		}
		if compareProfileScores(p2, p1, "") {
			t.Errorf("expected prof2 NOT to beat prof1")
		}
	})

	t.Run("both 5h < 90%: prioritize higher 5h quota", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "prof1", Score: 0.85, WeeklyScore: 0.20}
		p2 := ProfileScore{ProfileName: "prof2", Score: 0.70, WeeklyScore: 0.95}

		if !compareProfileScores(p1, p2, "") {
			t.Errorf("expected prof1 (5h 85%%) to beat prof2 (5h 70%%)")
		}
		if compareProfileScores(p2, p1, "") {
			t.Errorf("expected prof2 NOT to beat prof1")
		}
	})

	t.Run("both 5h < 90% and 5h equal: tie-break by higher weekly quota", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "prof1", Score: 0.75, WeeklyScore: 0.90}
		p2 := ProfileScore{ProfileName: "prof2", Score: 0.75, WeeklyScore: 0.50}

		if !compareProfileScores(p1, p2, "") {
			t.Errorf("expected prof1 (weekly 90%%) to beat prof2 (weekly 50%%) when 5h is tied")
		}
		if compareProfileScores(p2, p1, "") {
			t.Errorf("expected prof2 NOT to beat prof1")
		}
	})

	t.Run("all quotas equal: prefer currentDefault profile", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "active-prof", Score: 0.95, WeeklyScore: 0.80}
		p2 := ProfileScore{ProfileName: "other-prof", Score: 0.95, WeeklyScore: 0.80}

		if !compareProfileScores(p1, p2, "active-prof") {
			t.Errorf("expected currentDefault profile active-prof to win when quotas are equal")
		}
		if compareProfileScores(p2, p1, "active-prof") {
			t.Errorf("expected other-prof NOT to beat currentDefault active-prof")
		}
	})

	t.Run("all quotas equal and no currentDefault: alphabetical tie-break", func(t *testing.T) {
		p1 := ProfileScore{ProfileName: "alpha", Score: 0.95, WeeklyScore: 0.80}
		p2 := ProfileScore{ProfileName: "beta", Score: 0.95, WeeklyScore: 0.80}

		if !compareProfileScores(p1, p2, "") {
			t.Errorf("expected alphabetical order: alpha should beat beta")
		}
		if compareProfileScores(p2, p1, "") {
			t.Errorf("expected beta NOT to beat alpha")
		}
	})

	t.Run("missing weekly quota (-1.0) falls back to 5h quota cleanly", func(t *testing.T) {
		// prof1 has 5h = 95%, no weekly bucket (-1.0) -> effectiveWeekly = 95%
		// prof2 has 5h = 92%, weekly = 80% -> effectiveWeekly = 80%
		p1 := ProfileScore{ProfileName: "prof1", Score: 0.95, WeeklyScore: -1.0}
		p2 := ProfileScore{ProfileName: "prof2", Score: 0.92, WeeklyScore: 0.80}

		if !compareProfileScores(p1, p2, "") {
			t.Errorf("expected prof1 with no weekly bucket (effective 95%%) to beat prof2 (80%%)")
		}
		if compareProfileScores(p2, p1, "") {
			t.Errorf("expected prof2 NOT to beat prof1")
		}
	})

	t.Run("weekly >= 20% beats weekly < 20% regardless of 5h", func(t *testing.T) {
		pLowWk := ProfileScore{ProfileName: "low-wk", Score: 0.98, WeeklyScore: 0.15}
		pHealthyWk := ProfileScore{ProfileName: "healthy-wk", Score: 0.70, WeeklyScore: 0.80}

		if !compareProfileScores(pHealthyWk, pLowWk, "") {
			t.Errorf("expected healthy-wk (5h 70%%, wk 80%%) to beat low-wk (5h 98%%, wk 15%%)")
		}
		if compareProfileScores(pLowWk, pHealthyWk, "") {
			t.Errorf("expected low-wk NOT to beat healthy-wk")
		}
	})

	t.Run("usable quota beats exhausted 0% weekly even when both < 20%", func(t *testing.T) {
		pExhaustedWk := ProfileScore{ProfileName: "exhausted-wk", Score: 0.95, WeeklyScore: 0.0}
		pUsableWk := ProfileScore{ProfileName: "usable-wk", Score: 0.75, WeeklyScore: 0.15}

		if !compareProfileScores(pUsableWk, pExhaustedWk, "") {
			t.Errorf("expected usable-wk (wk 15%%) to beat exhausted-wk (wk 0%%)")
		}
		if compareProfileScores(pExhaustedWk, pUsableWk, "") {
			t.Errorf("expected exhausted-wk NOT to beat usable-wk")
		}
	})

	t.Run("unactivated weekly 100% with 5h >= 50% beats active profile with higher 5h", func(t *testing.T) {
		pActive := ProfileScore{ProfileName: "active", Score: 0.95, WeeklyScore: 0.99}
		pUnactivated := ProfileScore{ProfileName: "unactivated", Score: 0.85, WeeklyScore: 1.0}

		if !compareProfileScores(pUnactivated, pActive, "") {
			t.Errorf("expected unactivated (wk 100%%, 5h 85%%) to beat active (wk 99%%, 5h 95%%)")
		}
		if compareProfileScores(pActive, pUnactivated, "") {
			t.Errorf("expected active NOT to beat unactivated")
		}
	})

	t.Run("weekly 100% with 5h < 50% is not prioritized as unactivated", func(t *testing.T) {
		pActive := ProfileScore{ProfileName: "active", Score: 0.95, WeeklyScore: 0.80}
		pLow5H := ProfileScore{ProfileName: "low-5h", Score: 0.45, WeeklyScore: 1.0}

		if !compareProfileScores(pActive, pLow5H, "") {
			t.Errorf("expected active (5h 95%%, wk 80%%) to beat low-5h (5h 45%%, wk 100%%)")
		}
		if compareProfileScores(pLow5H, pActive, "") {
			t.Errorf("expected low-5h NOT to beat active")
		}
	})
}

func TestSelectBestProfileWeeklyPreference(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	// Create two profiles with tokens and mock cached quotas
	p1Dir, err := Create("profile-heavy-week")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	p2Dir, err := Create("profile-fresh-week")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Write tokens
	tokenData := []byte(`{"token":{"access_token":"mock-token","expiry":"2030-01-01T00:00:00Z"}}`)
	t1Path := filepath.Join(p1Dir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(t1Path), 0700)
	_ = os.WriteFile(t1Path, tokenData, 0600)
	t2Path := filepath.Join(p2Dir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(t2Path), 0700)
	_ = os.WriteFile(t2Path, tokenData, 0600)

	// Save cached quotas:
	// profile-heavy-week: 5h = 98%, weekly = 20%
	// profile-fresh-week: 5h = 92%, weekly = 85%
	q1 := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []QuotaBucket{
					{Window: "5h", RemainingFraction: 0.98},
					{Window: "weekly", RemainingFraction: 0.20},
				},
			},
		},
	}
	q2 := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []QuotaBucket{
					{Window: "5h", RemainingFraction: 0.92},
					{Window: "weekly", RemainingFraction: 0.85},
				},
			},
		},
	}

	if err := SaveCachedQuota("profile-heavy-week", q1); err != nil {
		t.Fatalf("SaveCachedQuota failed: %v", err)
	}
	if err := SaveCachedQuota("profile-fresh-week", q2); err != nil {
		t.Fatalf("SaveCachedQuota failed: %v", err)
	}

	ctx := context.Background()
	best, err := SelectBestProfileDetailed(ctx)
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}

	if best.ProfileName != "profile-fresh-week" {
		t.Errorf("expected 'profile-fresh-week' (weekly 85%%) to be selected, got %q (score: %f, weekly: %f)",
			best.ProfileName, best.Score, best.WeeklyScore)
	}
	if best.Score != 0.92 {
		t.Errorf("expected score 0.92, got %f", best.Score)
	}
	if best.WeeklyScore != 0.85 {
		t.Errorf("expected weekly score 0.85, got %f", best.WeeklyScore)
	}
}

func TestSelectBestProfileFast(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1Dir, err := Create("fast-low")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	p2Dir, err := Create("fast-high")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	tokenData := []byte(`{"token":{"access_token":"mock-token","expiry":"2030-01-01T00:00:00Z"}}`)
	for _, dir := range []string{p1Dir, p2Dir} {
		tokPath := filepath.Join(dir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
		_ = os.MkdirAll(filepath.Dir(tokPath), 0700)
		_ = os.WriteFile(tokPath, tokenData, 0600)
	}

	// Without any cached quota, SelectBestProfileFast returns ok=false, err=nil so caller falls back to network.
	if best, ok, fastErr := SelectBestProfileFast(15 * time.Minute); fastErr != nil || ok || best != nil {
		t.Fatalf("expected (nil, false, nil) without cache, got (%+v, %v, %v)", best, ok, fastErr)
	}

	_ = SaveCachedQuota("fast-low", &QuotaSummary{
		Groups: []QuotaGroup{{DisplayName: "Gemini", Buckets: []QuotaBucket{{Window: "5h", RemainingFraction: 0.40}}}},
	})
	_ = SaveCachedQuota("fast-high", &QuotaSummary{
		Groups: []QuotaGroup{{DisplayName: "Gemini", Buckets: []QuotaBucket{{Window: "5h", RemainingFraction: 0.95}}}},
	})

	best, ok, fastErr := SelectBestProfileFast(15 * time.Minute)
	if fastErr != nil || !ok || best == nil {
		t.Fatalf("expected fast cache hit, got (%+v, %v, %v)", best, ok, fastErr)
	}
	if best.ProfileName != "fast-high" {
		t.Errorf("expected 'fast-high', got %q", best.ProfileName)
	}
}

func TestSelectWinningProfileScore_WeeklyThreshold(t *testing.T) {
	t.Run("skips high-priority profile with weekly < 20% when healthy alternative exists", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "high-prio-low-wk", Priority: 10, Score: 1.0, WeeklyScore: 0.19, Active: true},
			{ProfileName: "low-prio-healthy", Priority: 1, Score: 0.60, WeeklyScore: 0.50, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "low-prio-healthy" {
			t.Fatalf("expected 'low-prio-healthy', got %+v", winner)
		}
	})

	t.Run("skips weekly < 20% even when all profiles have 5h < 50%", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "low-wk", Priority: 10, Score: 0.45, WeeklyScore: 0.10, Active: true},
			{ProfileName: "healthy-wk", Priority: 1, Score: 0.30, WeeklyScore: 0.80, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "healthy-wk" {
			t.Fatalf("expected 'healthy-wk', got %+v", winner)
		}
	})

	t.Run("does not pick <= 2% 5h profile just because its weekly is >= 20%", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "exhausted-5h", Priority: 10, Score: 0.0, WeeklyScore: 0.90, Active: true},
			{ProfileName: "near-empty-5h", Priority: 10, Score: 0.02, WeeklyScore: 0.95, Active: true},
			{ProfileName: "usable-low-wk", Priority: 1, Score: 0.80, WeeklyScore: 0.15, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "usable-low-wk" {
			t.Fatalf("expected 'usable-low-wk', got %+v", winner)
		}
	})

	t.Run("skips <= 2% weekly profile in < 20% fallback", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "near-empty-wk", Priority: 10, Score: 0.95, WeeklyScore: 0.02, Active: true},
			{ProfileName: "usable-low-wk", Priority: 1, Score: 0.80, WeeklyScore: 0.15, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "usable-low-wk" {
			t.Fatalf("expected 'usable-low-wk', got %+v", winner)
		}
	})

	t.Run("falls back to weekly < 20% profiles when all usable profiles are < 20%", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "exhausted-wk", Priority: 10, Score: 0.95, WeeklyScore: 0.0, Active: true},
			{ProfileName: "low-wk-1", Priority: 1, Score: 0.92, WeeklyScore: 0.10, Active: true},
			{ProfileName: "low-wk-2", Priority: 1, Score: 0.95, WeeklyScore: 0.18, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "low-wk-2" {
			t.Fatalf("expected 'low-wk-2' (usable, wk 18%%), got %+v", winner)
		}
	})

	t.Run("boundary 20% weekly is treated as healthy", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "below-20", Priority: 10, Score: 0.95, WeeklyScore: 0.19, Active: true},
			{ProfileName: "at-20", Priority: 1, Score: 0.70, WeeklyScore: 0.20, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "at-20" {
			t.Fatalf("expected 'at-20', got %+v", winner)
		}
	})

	t.Run("unactivated weekly 100% beats higher priority active profile", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "high-prio-active", Priority: 10, Score: 0.98, WeeklyScore: 0.85, Active: true},
			{ProfileName: "low-prio-unactivated", Priority: 1, Score: 0.85, WeeklyScore: 1.0, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "low-prio-unactivated" {
			t.Fatalf("expected 'low-prio-unactivated', got %+v", winner)
		}
	})

	t.Run("multiple unactivated profiles respect priority then 5h quota", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "active-high-prio", Priority: 20, Score: 0.98, WeeklyScore: 0.95, Active: true},
			{ProfileName: "unact-low-prio", Priority: 1, Score: 1.0, WeeklyScore: 1.0, Active: true},
			{ProfileName: "unact-high-prio-85", Priority: 5, Score: 0.85, WeeklyScore: 1.0, Active: true},
			{ProfileName: "unact-high-prio-100", Priority: 5, Score: 1.0, WeeklyScore: 1.0, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "unact-high-prio-100" {
			t.Fatalf("expected 'unact-high-prio-100', got %+v", winner)
		}
	})

	t.Run("does not prioritize weekly 100% when 5h is below 50%", func(t *testing.T) {
		scores := []ProfileScore{
			{ProfileName: "active-healthy", Priority: 5, Score: 0.90, WeeklyScore: 0.70, Active: true},
			{ProfileName: "unact-low-5h", Priority: 10, Score: 0.40, WeeklyScore: 1.0, Active: true},
		}
		winner := selectWinningProfileScore(scores, "")
		if winner == nil || winner.ProfileName != "active-healthy" {
			t.Fatalf("expected 'active-healthy', got %+v", winner)
		}
	})
}

func TestSelectBestProfileFast_WeeklyThresholdFallback(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1Dir, err := Create("high5h-lowwk")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	p2Dir, err := Create("mid5h-highwk")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	tokenData := []byte(`{"token":{"access_token":"mock-token","expiry":"2030-01-01T00:00:00Z"}}`)
	for _, dir := range []string{p1Dir, p2Dir} {
		tokPath := filepath.Join(dir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
		_ = os.MkdirAll(filepath.Dir(tokPath), 0700)
		_ = os.WriteFile(tokPath, tokenData, 0600)
	}

	_ = SaveCachedQuota("high5h-lowwk", &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Gemini Models",
			Buckets: []QuotaBucket{
				{Window: "5h", RemainingFraction: 0.98},
				{Window: "weekly", RemainingFraction: 0.12},
			},
		}},
	})
	_ = SaveCachedQuota("mid5h-highwk", &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Gemini Models",
			Buckets: []QuotaBucket{
				{Window: "5h", RemainingFraction: 0.75},
				{Window: "weekly", RemainingFraction: 0.80},
			},
		}},
	})

	best, ok, fastErr := SelectBestProfileFast(15 * time.Minute)
	if fastErr != nil || !ok || best == nil {
		t.Fatalf("expected fast cache hit, got (%+v, %v, %v)", best, ok, fastErr)
	}
	if best.ProfileName != "mid5h-highwk" {
		t.Errorf("expected 'mid5h-highwk' when 'high5h-lowwk' has weekly < 20%%, got %q", best.ProfileName)
	}

	// Now update mid5h-highwk to also have < 20% weekly -> should fall back to picking among them.
	_ = SaveCachedQuota("mid5h-highwk", &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Gemini Models",
			Buckets: []QuotaBucket{
				{Window: "5h", RemainingFraction: 0.75},
				{Window: "weekly", RemainingFraction: 0.18},
			},
		}},
	})

	bestFallback, ok, fastErr := SelectBestProfileFast(15 * time.Minute)
	if fastErr != nil || !ok || bestFallback == nil {
		t.Fatalf("expected fast cache fallback hit when all < 20%% weekly, got (%+v, %v, %v)", bestFallback, ok, fastErr)
	}
	if bestFallback.ProfileName != "high5h-lowwk" {
		t.Errorf("expected 'high5h-lowwk' in fallback when all weekly < 20%%, got %q", bestFallback.ProfileName)
	}
}

func setupTestProfileWithToken(t *testing.T, name string) {
	t.Helper()
	pDir, err := Create(name)
	if err != nil {
		t.Fatalf("Create(%q) failed: %v", name, err)
	}
	tokPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokPath), 0700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	tokenData := []byte(`{"token":{"access_token":"mock-token","expiry":"2030-01-01T00:00:00Z"}}`)
	if err := os.WriteFile(tokPath, tokenData, 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
}

func writeTestQuotaCache(t *testing.T, profileName string, summary *QuotaSummary, updatedAt time.Time) {
	t.Helper()
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		t.Fatalf("GetProfileDir(%q) failed: %v", profileName, err)
	}
	entry := CachedProfileQuota{
		Summary:         summary,
		UpdatedAt:       updatedAt,
		GeminiUpdatedAt: updatedAt,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if err := WriteFileAtomic(filepath.Join(pDir, quotaCacheFilename), data, 0600); err != nil {
		t.Fatalf("WriteFileAtomic failed: %v", err)
	}
}

func geminiSummary(frac5h, fracWk float64, reset5h, resetWk time.Time) *QuotaSummary {
	return &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Gemini Models",
			Buckets: []QuotaBucket{
				{BucketID: "gemini-5h", Window: "5h", RemainingFraction: frac5h, ResetTime: reset5h},
				{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: fracWk, ResetTime: resetWk},
			},
		}},
	}
}

func stubAutoHooks(t *testing.T, now time.Time, waitBudget time.Duration, fetchFn func(context.Context, string) (*QuotaSummary, error)) {
	t.Helper()
	prevFetch := autoFetchQuotaFn
	prevNow := autoNowFn
	prevBudget := autoQuotaWaitBudget
	autoFetchQuotaFn = fetchFn
	autoNowFn = func() time.Time { return now }
	autoQuotaWaitBudget = waitBudget
	t.Cleanup(func() {
		autoFetchQuotaFn = prevFetch
		autoNowFn = prevNow
		autoQuotaWaitBudget = prevBudget
	})
}

func TestIsKnownLowWeeklyUntilReset(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(4 * time.Hour)
	past := now.Add(-1 * time.Hour)

	if !isKnownLowWeeklyUntilReset(geminiSummary(1.0, 0.07, future, future), now) {
		t.Errorf("expected low Gemini weekly with future reset to return true")
	}
	if isKnownLowWeeklyUntilReset(geminiSummary(1.0, 0.07, future, past), now) {
		t.Errorf("expected past weekly reset to return false")
	}
	if isKnownLowWeeklyUntilReset(geminiSummary(1.0, 0.07, future, time.Time{}), now) {
		t.Errorf("expected zero weekly reset to return false")
	}
	if isKnownLowWeeklyUntilReset(geminiSummary(1.0, 0.25, future, future), now) {
		t.Errorf("expected healthy weekly (>= 20%%) to return false")
	}
	// 3P-only low weekly must not defer Gemini selection.
	threePOnly := &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Claude and GPT models",
			Buckets: []QuotaBucket{
				{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 0.05, ResetTime: future},
			},
		}},
	}
	if isKnownLowWeeklyUntilReset(threePOnly, now) {
		t.Errorf("expected 3P-only low weekly summary to return false")
	}
}

func TestSelectBestProfileDetailed_UsesFreshCacheWithoutFetching(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	now := time.Now().UTC()
	future := now.Add(3 * time.Hour)
	setupTestProfileWithToken(t, "alpha")
	setupTestProfileWithToken(t, "beta")

	// 90s old: older than FetchQuota's 45s TTL, newer than AutoQuotaCacheFreshTTL (2m).
	writeTestQuotaCache(t, "alpha", geminiSummary(0.95, 0.50, future, future), now.Add(-90*time.Second))
	writeTestQuotaCache(t, "beta", geminiSummary(0.98, 0.85, future, future), now.Add(-90*time.Second))

	var fetchCalls atomic.Int32
	stubAutoHooks(t, now, 50*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		fetchCalls.Add(1)
		return geminiSummary(1.0, 1.0, future, future), nil
	})

	best, err := SelectBestProfileDetailed(context.Background())
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}
	if best.ProfileName != "beta" {
		t.Errorf("expected 'beta', got %q", best.ProfileName)
	}
	if fetchCalls.Load() != 0 {
		t.Errorf("expected 0 live fetches for fresh (< 2m) caches, got %d", fetchCalls.Load())
	}
}

func TestSelectBestProfileDetailed_RefetchesExpiredResetOrMissingGemini(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	now := time.Now().UTC()
	future := now.Add(3 * time.Hour)
	past := now.Add(-5 * time.Minute)
	setupTestProfileWithToken(t, "expired-win")
	setupTestProfileWithToken(t, "no-gemini")

	writeTestQuotaCache(t, "expired-win", geminiSummary(0.20, 0.60, past, future), now.Add(-10*time.Second))
	writeTestQuotaCache(t, "no-gemini", &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Claude and GPT models",
			Buckets:     []QuotaBucket{{BucketID: "3p-5h", Window: "5h", RemainingFraction: 1.0, ResetTime: future}},
		}},
	}, now.Add(-10*time.Second))

	var mu sync.Mutex
	fetched := make(map[string]bool)
	stubAutoHooks(t, now, 200*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		mu.Lock()
		fetched[name] = true
		mu.Unlock()
		if name == "expired-win" {
			return geminiSummary(0.70, 0.70, future, future), nil
		}
		return geminiSummary(0.95, 0.90, future, future), nil
	})

	best, err := SelectBestProfileDetailed(context.Background())
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}
	if best.ProfileName != "no-gemini" {
		t.Errorf("expected 'no-gemini', got %q", best.ProfileName)
	}
	if !fetched["expired-win"] || !fetched["no-gemini"] {
		t.Errorf("expected both profiles to be fetched live, got %v", fetched)
	}
}

func TestSelectBestProfileDetailed_DefersStaleLowWeeklyAndRefreshesAsync(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	now := time.Now().UTC()
	future := now.Add(4 * time.Hour)
	setupTestProfileWithToken(t, "healthy")
	setupTestProfileWithToken(t, "low-weekly")

	writeTestQuotaCache(t, "healthy", geminiSummary(0.95, 0.80, future, future), now.Add(-30*time.Second))
	writeTestQuotaCache(t, "low-weekly", geminiSummary(1.0, 0.07, future, future), now.Add(-7*time.Hour))

	bgDone := make(chan struct{})
	releaseBG := make(chan struct{})
	stubAutoHooks(t, now, 50*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		if name != "low-weekly" {
			t.Errorf("unexpected fetch for %q", name)
		}
		defer close(bgDone)
		<-releaseBG
		return geminiSummary(1.0, 0.07, future, future), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	best, err := SelectBestProfileDetailed(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}
	if best.ProfileName != "healthy" {
		t.Errorf("expected 'healthy', got %q", best.ProfileName)
	}
	if elapsed > 250*time.Millisecond {
		t.Errorf("expected instant return without waiting for low-weekly profile, took %v", elapsed)
	}

	close(releaseBG)
	select {
	case <-bgDone:
	case <-time.After(time.Second):
		t.Fatalf("expected deferred low-weekly profile to refresh asynchronously")
	}
}

func TestSelectBestProfileDetailed_PromotesDeferredWhenNoHealthyCandidate(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	now := time.Now().UTC()
	future := now.Add(4 * time.Hour)
	setupTestProfileWithToken(t, "fresh-low")
	setupTestProfileWithToken(t, "deferred-low")

	writeTestQuotaCache(t, "fresh-low", geminiSummary(0.90, 0.10, future, future), now.Add(-30*time.Second))
	writeTestQuotaCache(t, "deferred-low", geminiSummary(0.80, 0.10, future, future), now.Add(-2*time.Hour))

	var fetched atomic.Bool
	stubAutoHooks(t, now, 100*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		if name == "deferred-low" {
			fetched.Store(true)
			return geminiSummary(0.95, 0.80, future, future), nil
		}
		return geminiSummary(0.90, 0.10, future, future), nil
	})

	best, err := SelectBestProfileDetailed(context.Background())
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}
	if !fetched.Load() {
		t.Fatalf("expected deferred low-weekly profile to be fetched live when no healthy candidate exists")
	}
	if best.ProfileName != "deferred-low" {
		t.Errorf("expected promoted 'deferred-low', got %q", best.ProfileName)
	}
}

func TestSelectBestProfileDetailed_WaitBudgetUsesFallbackAndKeepsWarming(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	now := time.Now().UTC()
	future := now.Add(4 * time.Hour)
	setupTestProfileWithToken(t, "fresh-ok")
	setupTestProfileWithToken(t, "slow-recent-fb")
	setupTestProfileWithToken(t, "slow-stale-fb")

	writeTestQuotaCache(t, "fresh-ok", geminiSummary(0.92, 0.70, future, future), now.Add(-30*time.Second))
	// 5m old fallback cache (<= 15m): eligible to compete when wait budget expires.
	writeTestQuotaCache(t, "slow-recent-fb", geminiSummary(0.95, 0.90, future, future), now.Add(-5*time.Minute))
	// 2h old fallback cache (> 15m): too old to trust over fresh-ok when missing wait budget.
	writeTestQuotaCache(t, "slow-stale-fb", geminiSummary(1.00, 1.00, future, future), now.Add(-2*time.Hour))

	releaseSlow := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var ctxCancelledAfterReturn atomic.Bool

	stubAutoHooks(t, now, 60*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		defer wg.Done()
		<-releaseSlow
		if ctx.Err() != nil {
			ctxCancelledAfterReturn.Store(true)
		}
		return geminiSummary(0.95, 0.90, future, future), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	best, err := SelectBestProfileDetailed(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}
	if best.ProfileName != "slow-recent-fb" {
		t.Errorf("expected recent fallback 'slow-recent-fb' (ignoring stale 'slow-stale-fb'), got %q", best.ProfileName)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("expected return near wait budget (60ms), took %v", elapsed)
	}

	// Unblock slow fetches after return and verify their context was NOT canceled on early exit.
	close(releaseSlow)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("expected slow background refreshes to complete")
	}
	if ctxCancelledAfterReturn.Load() {
		t.Errorf("expected slow fetch context to remain active after wait-budget return")
	}
}

func TestSelectBestProfileDetailed_WaitsPastBudgetWithoutHealthyResult(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	now := time.Now().UTC()
	future := now.Add(4 * time.Hour)
	setupTestProfileWithToken(t, "cold-slow")

	stubAutoHooks(t, now, 30*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		time.Sleep(80 * time.Millisecond)
		return geminiSummary(0.85, 0.75, future, future), nil
	})

	best, err := SelectBestProfileDetailed(context.Background())
	if err != nil {
		t.Fatalf("SelectBestProfileDetailed failed: %v", err)
	}
	if best.ProfileName != "cold-slow" || best.Score != 0.85 {
		t.Errorf("expected live result from 'cold-slow' (0.85), got %+v", best)
	}
}

func TestSelectBestProfileDetailed_FetchesMoreThanSixProfilesConcurrently(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	const numProfiles = 8
	for i := 0; i < numProfiles; i++ {
		setupTestProfileWithToken(t, "p"+string(rune('a'+i)))
	}

	now := time.Now().UTC()
	future := now.Add(4 * time.Hour)
	var entered atomic.Int32
	allEntered := make(chan struct{})
	stubAutoHooks(t, now, 500*time.Millisecond, func(ctx context.Context, name string) (*QuotaSummary, error) {
		if entered.Add(1) == numProfiles {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return geminiSummary(0.90, 0.80, future, future), nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	best, err := SelectBestProfileDetailed(ctx)
	if err != nil {
		t.Fatalf("expected all %d profiles to run concurrently without deadlock: %v", numProfiles, err)
	}
	if best == nil || best.Score != 0.90 {
		t.Fatalf("unexpected best score: %+v", best)
	}
}
