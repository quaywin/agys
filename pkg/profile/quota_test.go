package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFormatResetTime(t *testing.T) {
	// Full quota (1.0 fraction) should return "-"
	if got := FormatResetTime(time.Now().Add(2*time.Hour), 1.0); got != "-" {
		t.Errorf("expected '-', got %q", got)
	}

	// Zero reset time should return "-"
	if got := FormatResetTime(time.Time{}, 0.5); got != "-" {
		t.Errorf("expected '-', got %q", got)
	}

	// Past reset time should return "refreshing"
	if got := FormatResetTime(time.Now().Add(-1*time.Minute), 0.5); got != "refreshing" {
		t.Errorf("expected 'refreshing', got %q", got)
	}

	// Future 2 days 4 hours
	t1 := time.Now().Add(2*24*time.Hour + 4*time.Hour + 30*time.Minute)
	got1 := FormatResetTime(t1, 0.5)
	if !strings.HasPrefix(got1, "in 2d 4h") {
		t.Errorf("expected 'in 2d 4h...', got %q", got1)
	}

	// Future 1 hour 45 minutes
	t2 := time.Now().Add(1*time.Hour + 45*time.Minute + 10*time.Second)
	got2 := FormatResetTime(t2, 0.5)
	if !strings.HasPrefix(got2, "in 1h 45m") {
		t.Errorf("expected 'in 1h 45m...', got %q", got2)
	}

	// Future 15 minutes
	t3 := time.Now().Add(15 * time.Minute)
	got3 := FormatResetTime(t3, 0.5)
	if !strings.HasPrefix(got3, "in 15m") && !strings.HasPrefix(got3, "in 14m") {
		t.Errorf("expected 'in 15m' or 'in 14m', got %q", got3)
	}

	// Less than 1 minute
	t4 := time.Now().Add(30 * time.Second)
	got4 := FormatResetTime(t4, 0.5)
	if got4 != "in <1m" && got4 != "in 1m" {
		t.Errorf("expected 'in <1m' or 'in 1m', got %q", got4)
	}
}

func TestFormatCompactResetTime(t *testing.T) {
	// Full quota (1.0 fraction) should return ""
	if got := FormatCompactResetTime(time.Now().Add(2*time.Hour), 1.0); got != "" {
		t.Errorf("expected '', got %q", got)
	}

	// Zero reset time should return ""
	if got := FormatCompactResetTime(time.Time{}, 0.5); got != "" {
		t.Errorf("expected '', got %q", got)
	}

	// Past reset time should return "due"
	if got := FormatCompactResetTime(time.Now().Add(-1*time.Minute), 0.5); got != "due" {
		t.Errorf("expected 'due', got %q", got)
	}

	// Future 2 days 4 hours -> "2d4h"
	t1 := time.Now().Add(2*24*time.Hour + 4*time.Hour + 30*time.Minute)
	got1 := FormatCompactResetTime(t1, 0.5)
	if !strings.HasPrefix(got1, "2d4h") {
		t.Errorf("expected '2d4h...', got %q", got1)
	}

	// Future 1 hour 45 minutes -> "1h45m"
	t2 := time.Now().Add(1*time.Hour + 45*time.Minute + 10*time.Second)
	got2 := FormatCompactResetTime(t2, 0.5)
	if !strings.HasPrefix(got2, "1h45m") && !strings.HasPrefix(got2, "1h44m") {
		t.Errorf("expected '1h45m...', got %q", got2)
	}

	// Future 15 minutes -> "15m"
	t3 := time.Now().Add(15 * time.Minute)
	got3 := FormatCompactResetTime(t3, 0.5)
	if got3 != "15m" && got3 != "14m" {
		t.Errorf("expected '15m' or '14m', got %q", got3)
	}
}

func TestProgressBar(t *testing.T) {
	if bar := ProgressBar(1.0, 10); bar != "██████████" {
		t.Errorf("expected '██████████', got %q", bar)
	}

	if bar := ProgressBar(0.5, 10); bar != "█████░░░░░" {
		t.Errorf("expected '█████░░░░░', got %q", bar)
	}

	if bar := ProgressBar(0.0, 10); bar != "░░░░░░░░░░" {
		t.Errorf("expected '░░░░░░░░░░', got %q", bar)
	}
}

func TestRenderQuotaTable(t *testing.T) {
	resetIn2h := time.Now().Add(2*time.Hour + 30*time.Minute)
	resetIn3d := time.Now().Add(3*24*time.Hour + 5*time.Hour)

	results := []ProfileQuotaInfo{
		{
			ProfileName: "work",
			Email:       "work@example.com",
			Tier:        "Pro Trial",
			Active:      true,
			Quota: &QuotaSummary{
				Groups: []QuotaGroup{
					{
						DisplayName: "Gemini 2.5 Flash",
						Buckets: []QuotaBucket{
							{
								Window:            "5h",
								RemainingFraction: 0.5,
								ResetTime:         resetIn2h,
							},
							{
								Window:            "weekly",
								RemainingFraction: 0.8,
								ResetTime:         resetIn3d,
							},
						},
					},
					{
						DisplayName: "Claude and GPT models",
						Buckets: []QuotaBucket{
							{
								Window:            "5h",
								RemainingFraction: 0.996,
								ResetTime:         resetIn2h,
							},
							{
								Window:            "weekly",
								RemainingFraction: 1.0,
								ResetTime:         resetIn3d,
							},
						},
					},
				},
			},
		},
		{
			ProfileName: "personal",
			Email:       "personal@example.com",
			Active:      false,
			Error:       "not logged in with a very long error detail that should not stretch quota columns",
		},
		{
			ProfileName: "newaccount",
			Email:       "new@example.com",
			Active:      true,
			Quota: &QuotaSummary{
				Groups: []QuotaGroup{
					{
						DisplayName: "Gemini Models",
						Buckets: []QuotaBucket{
							{
								Window:            "weekly",
								RemainingFraction: 1.0,
								ResetTime:         resetIn3d,
							},
						},
					},
				},
			},
		},
	}

	var buf bytes.Buffer
	priorities := map[string]int{"work": 10, "personal": 0}
	RenderQuotaTable(&buf, results, "work", priorities)

	out := buf.String()
	t.Logf("Rendered table output:\n%s", out)

	for _, want := range []string{"PROFILE", "TIER", "GEMINI 5H", "GEMINI WK", "CLAUDE/GPT 5H", "CLAUDE/GPT WK"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected header %q in table output, got:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"EMAIL", "CONFIG", "PRIO", "RESET (5H)", "RESET (WEEKLY)", "work@example.com"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("expected verbose column/value %q to be omitted from compact table, got:\n%s", unwanted, out)
		}
	}
	if !strings.Contains(out, "Pro Trial") {
		t.Errorf("expected 'Pro Trial' tier in table output, got:\n%s", out)
	}

	if !strings.Contains(out, "work (default)") {
		t.Errorf("expected 'work (default)' in output, got:\n%s", out)
	}

	if !strings.Contains(out, "50% (2h30m)") && !strings.Contains(out, "50% (2h29m)") {
		t.Errorf("expected compact 5h cell '50%% (2h30m)' in output, got:\n%s", out)
	}

	if !strings.Contains(out, "80% (3d5h)") && !strings.Contains(out, "80% (3d4h)") {
		t.Errorf("expected compact weekly cell '80%% (3d5h)' in output, got:\n%s", out)
	}

	// Non-full 99.6% must clamp to 99% rather than misleadingly displaying 100% with a reset time.
	if !strings.Contains(out, "99% (2h30m)") && !strings.Contains(out, "99% (2h29m)") {
		t.Errorf("expected clamped '99%%' cell for 0.996 fraction, got:\n%s", out)
	}

	if !strings.Contains(out, "[!] Error: not logged in") {
		t.Errorf("expected error message in output for inactive profile, got:\n%s", out)
	}

	// Verify long error row did not stretch or break GEMINI WK column alignment for rows before and after it.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Errorf("expected 4 compact lines (header + 3 profiles), got %d:\n%s", len(lines), out)
	} else {
		headerIdx := strings.Index(lines[0], "GEMINI WK")
		workIdx := strings.Index(lines[1], "80%")
		newIdx := strings.Index(lines[3], "100%")
		// newaccount has 100% in GEMINI 5H and 100% in GEMINI WK; check the second 100% matches headerIdx
		newWkIdx := strings.LastIndex(lines[3], "100%")
		if headerIdx <= 0 || headerIdx != workIdx || newIdx < 0 || headerIdx != newWkIdx {
			t.Errorf("expected GEMINI WK column alignment unaffected by long error row (header=%d, work=%d, newWk=%d):\n%s", headerIdx, workIdx, newWkIdx, out)
		}
	}

	if !strings.Contains(out, "newaccount") || !strings.Contains(out, "100%") {
		t.Errorf("expected newaccount to show full 100%% quota, got:\n%s", out)
	}

	// Verify partial weekly-only group (< 1.0) does NOT mirror weekly into GEMINI 5H,
	// and sub-1% values render as <1%, and extra groups render on an indented sub-row.
	partialAndExtra := []ProfileQuotaInfo{
		{
			ProfileName: "partial",
			Email:       "partial@example.com",
			Active:      true,
			Quota: &QuotaSummary{
				Groups: []QuotaGroup{
					{
						DisplayName: "Gemini Models",
						Buckets: []QuotaBucket{
							{
								Window:            "weekly",
								RemainingFraction: 0.56,
								ResetTime:         resetIn3d,
							},
						},
					},
					{
						DisplayName: "Gemini 4 Hydrogen",
						Buckets: []QuotaBucket{
							{
								Window:            "5h",
								RemainingFraction: 0.003,
								ResetTime:         resetIn2h,
							},
							{
								Window:            "weekly",
								RemainingFraction: 0.72,
								ResetTime:         resetIn3d,
							},
						},
					},
				},
			},
		},
	}
	var pBuf bytes.Buffer
	RenderQuotaTable(&pBuf, partialAndExtra, "", nil)
	pOut := pBuf.String()
	if !strings.Contains(pOut, "N/A") || !strings.Contains(pOut, "56% (3d") {
		t.Errorf("expected N/A for missing 5h when weekly is 56%%, got:\n%s", pOut)
	}
	if !strings.Contains(pOut, "└ Gemini 4 Hydrogen") || !strings.Contains(pOut, "<1% (2h") {
		t.Errorf("expected extra group sub-row with <1%% cell, got:\n%s", pOut)
	}
}

func TestTokenFingerprintedEmailCache(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("AGYS_DIR", tmpDir)

	pName := "testprofile"
	pDir, err := Create(pName)
	if err != nil {
		t.Fatalf("failed to create profile: %v", err)
	}

	// No token -> GetCachedEmail should return error
	if _, err := GetCachedEmail(pName); err == nil {
		t.Errorf("expected error when token file does not exist, got nil")
	}

	// Create a dummy token
	tokenPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0700); err != nil {
		t.Fatalf("failed to create token dir: %v", err)
	}
	dummyToken := `{"token":{"access_token":"access1","refresh_token":"refresh1"}}`
	if err := os.WriteFile(tokenPath, []byte(dummyToken), 0600); err != nil {
		t.Fatalf("failed to write token: %v", err)
	}

	// Save email cache
	if err := SaveCachedEmail(pName, "user1@example.com"); err != nil {
		t.Fatalf("SaveCachedEmail failed: %v", err)
	}

	// Read email cache with matching token -> should succeed
	email, err := GetCachedEmail(pName)
	if err != nil || email != "user1@example.com" {
		t.Fatalf("expected 'user1@example.com', got email=%q err=%v", email, err)
	}

	// Update token (simulating login with new account)
	newToken := `{"token":{"access_token":"access2","refresh_token":"refresh2"}}`
	if err := os.WriteFile(tokenPath, []byte(newToken), 0600); err != nil {
		t.Fatalf("failed to update token: %v", err)
	}

	// Read email cache with changed token -> fingerprint mismatch, should return error
	if _, err := GetCachedEmail(pName); err == nil {
		t.Errorf("expected error due to fingerprint mismatch after token change, got nil")
	}
}

func TestGetProfileFullQuotaDetailsForModel(t *testing.T) {
	// Test matching Gemini vs Claude vs Default
	tmpDir := t.TempDir()
	t.Setenv("AGYS_DIR", tmpDir)
	pName := "testmodelquota"
	pDir, err := Create(pName)
	if err != nil {
		t.Fatalf("Create error: %v", err)
	}

	// Without token, should return error
	_, err = GetProfileFullQuotaDetailsForModel(context.Background(), pName, "claude-3-7-sonnet")
	if err == nil {
		t.Errorf("expected error without token, got nil")
	}

	// Write dummy token
	tokenPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0700)
	_ = os.WriteFile(tokenPath, []byte(`{"token":{"access_token":"fake"}}`), 0600)
}

func TestExtractModelQuotaDetails(t *testing.T) {
	now := time.Now()
	summary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Description: "gemini-2.5-pro, gemini-2.5-flash",
				Buckets: []QuotaBucket{
					{
						BucketID:          "5h",
						RemainingFraction: 0.75,
						ResetTime:         now.Add(2 * time.Hour),
					},
					{
						BucketID:          "weekly",
						RemainingFraction: 0.90,
						ResetTime:         now.Add(48 * time.Hour),
					},
				},
			},
			{
				DisplayName: "Claude Models",
				Description: "claude-3-7-sonnet, 3p",
				Buckets: []QuotaBucket{
					{
						BucketID:          "5h",
						RemainingFraction: 0.40,
						ResetTime:         now.Add(1 * time.Hour),
					},
					{
						BucketID:          "weekly",
						RemainingFraction: 0.60,
						ResetTime:         now.Add(24 * time.Hour),
					},
				},
			},
		},
	}

	// 1. Test nil summary
	if res := ExtractModelQuotaDetails(nil, "gemini-2.5-flash"); res != nil {
		t.Errorf("expected nil for nil summary, got %+v", res)
	}

	// 2. Test Gemini match
	geminiDetails := ExtractModelQuotaDetails(summary, "gemini-2.5-flash")
	if geminiDetails == nil || geminiDetails.Fraction5H != 0.75 || geminiDetails.FractionWeekly != 0.90 {
		t.Errorf("unexpected gemini details: %+v", geminiDetails)
	}

	// 3. Test Claude match
	claudeDetails := ExtractModelQuotaDetails(summary, "claude-3-7-sonnet")
	if claudeDetails == nil || claudeDetails.Fraction5H != 0.40 || claudeDetails.FractionWeekly != 0.60 {
		t.Errorf("unexpected claude details: %+v", claudeDetails)
	}

	// 4. Test Gemini 4 Hydrogen XHigh matching Gemini Models group and preferring dedicated Hydrogen group if present
	hSummary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Description: "Models within this group: Gemini 3.8 Flash",
				Buckets: []QuotaBucket{
					{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.90},
					{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.80},
				},
			},
			{
				DisplayName: "Gemini 4 Hydrogen",
				Description: "Models within this group: Gemini 4 Hydrogen",
				Buckets: []QuotaBucket{
					{BucketID: "hydrogen-5h", Window: "5h", RemainingFraction: 0.55},
					{BucketID: "hydrogen-weekly", Window: "weekly", RemainingFraction: 0.65},
				},
			},
		},
	}
	hDetails := ExtractModelQuotaDetails(hSummary, "gemini-4-hydrogen-xhigh")
	if hDetails == nil || hDetails.Fraction5H != 0.55 || hDetails.GroupName != "Gemini 4 Hydrogen" {
		t.Errorf("expected dedicated Gemini 4 Hydrogen group (0.55), got %+v", hDetails)
	}

	// 5. Test Orchestrator matches Gemini/Hydrogen quota instead of falling back to Claude 3P
	orchSummary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Claude Models",
				Description: "claude-opus-4-6-thinking, 3p",
				Buckets: []QuotaBucket{
					{BucketID: "3p-5h", Window: "5h", RemainingFraction: 0.15},
				},
			},
			{
				DisplayName: "Gemini Models",
				Description: "Gemini 3.8 Flash",
				Buckets: []QuotaBucket{
					{BucketID: "gem-5h", Window: "5h", RemainingFraction: 0.85},
				},
			},
			{
				DisplayName: "Gemini 4 Hydrogen",
				Description: "Gemini 4 Hydrogen",
				Buckets: []QuotaBucket{
					{BucketID: "hyd-5h", Window: "5h", RemainingFraction: 0.72},
				},
			},
		},
	}
	orchDetails := ExtractModelQuotaDetails(orchSummary, "Orchestrator")
	if orchDetails == nil || orchDetails.Fraction5H != 0.72 || orchDetails.GroupName != "Gemini 4 Hydrogen" {
		t.Errorf("expected Orchestrator to match Gemini 4 Hydrogen quota (0.72), got %+v", orchDetails)
	}

	// 6. Test family isolation: Gemini with weekly=0.65 (no 5h bucket) must NOT borrow 3p-5h from Claude
	isolatedSummary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Claude and GPT models",
				Description: "claude-sonnet-4-6, 3p",
				Buckets: []QuotaBucket{
					{BucketID: "3p-5h", Window: "5h", RemainingFraction: 0.12},
					{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 0.25},
				},
			},
			{
				DisplayName: "Gemini Models",
				Description: "Models within this group: Gemini 3.8 Flash",
				Buckets: []QuotaBucket{
					{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.65, ResetTime: now.Add(72 * time.Hour)},
				},
			},
		},
	}
	hydPartial := ExtractModelQuotaDetails(isolatedSummary, "gemini-4-hydrogen")
	if hydPartial == nil || hydPartial.GroupName != "Gemini Models" || hydPartial.FractionWeekly != 0.65 || hydPartial.Fraction5H != -1.0 {
		t.Errorf("expected Gemini Models weekly=0.65 and Fraction5H=-1 (no 3P bleed), got %+v", hydPartial)
	}

	// 7. Fresh Gemini account with weekly=1.0 (no 5h bucket) should report 1.0 5H with no timer and not borrow Claude's 0.12
	isolatedSummary.Groups[1].Buckets[0].RemainingFraction = 1.0
	freshHyd := ExtractModelQuotaDetails(isolatedSummary, "hydrogen")
	if freshHyd == nil || freshHyd.GroupName != "Gemini Models" || freshHyd.Fraction5H != 1.0 || freshHyd.FractionWeekly != 1.0 || freshHyd.ResetStr5H != "-" {
		t.Errorf("expected fresh Gemini 100%% 5H/Weekly with '-' reset, got %+v", freshHyd)
	}

	// 8. User-Agent must be >= 2.35.0
	ua := getAntigravityUserAgent()
	if !strings.HasPrefix(ua, "antigravity/") {
		t.Errorf("unexpected User-Agent: %q", ua)
	}
	ver := strings.Split(strings.TrimPrefix(ua, "antigravity/"), " ")[0]
	if compareSimpleVersions(ver, minAntigravityQuotaClientVer) < 0 {
		t.Errorf("User-Agent version %q must be >= %q", ver, minAntigravityQuotaClientVer)
	}

	// 9. Named Gemini group (score 50) must outrank an unrelated non-3P group (score 20) placed earlier
	unrelatedFirst := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Experimental Tools",
				Buckets: []QuotaBucket{
					{BucketID: "exp-5h", Window: "5h", RemainingFraction: 0.10},
				},
			},
			{
				DisplayName: "Gemini Models",
				Description: "Models within this group: Gemini 3.8 Flash",
				Buckets: []QuotaBucket{
					{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.88},
				},
			},
		},
	}
	resGemini := ExtractModelQuotaDetails(unrelatedFirst, "gemini-4-hydrogen")
	if resGemini == nil || resGemini.GroupName != "Gemini Models" || resGemini.Fraction5H != 0.88 {
		t.Errorf("expected Gemini Models (0.88) to outrank unrelated non-3P group, got %+v", resGemini)
	}

	// 10. Dedicated "Gemini 4 Neon" group should beat generic "Gemini Models" for gemini-4-neon and Orchestrator (Neon)
	neonSummary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Description: "Gemini 3.8 Flash",
				Buckets: []QuotaBucket{
					{BucketID: "gem-5h", Window: "5h", RemainingFraction: 0.90},
				},
			},
			{
				DisplayName: "Gemini 4 Neon",
				Description: "Gemini 4 Neon",
				Buckets: []QuotaBucket{
					{BucketID: "neon-5h", Window: "5h", RemainingFraction: 0.62},
				},
			},
		},
	}
	neonRes := ExtractModelQuotaDetails(neonSummary, "gemini-4-neon")
	if neonRes == nil || neonRes.GroupName != "Gemini 4 Neon" || neonRes.Fraction5H != 0.62 {
		t.Errorf("expected gemini-4-neon to match dedicated Gemini 4 Neon group (0.62), got %+v", neonRes)
	}
	orchNeonRes := ExtractModelQuotaDetails(neonSummary, "Orchestrator (Neon)")
	if orchNeonRes == nil || orchNeonRes.GroupName != "Gemini 4 Neon" || orchNeonRes.Fraction5H != 0.62 {
		t.Errorf("expected Orchestrator (Neon) to match dedicated Gemini 4 Neon group (0.62), got %+v", orchNeonRes)
	}
}

func TestGetProfileFullQuotaDetailsFast_FreshAndStale(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("AGYS_DIR", tmpDir)

	pName := "testfastquota"
	_, err := Create(pName)
	if err != nil {
		t.Fatalf("Create error: %v", err)
	}

	// 1. When no cache exists -> false
	if _, ok := GetProfileFullQuotaDetailsFast(pName, "gemini-2.5-flash"); ok {
		t.Errorf("expected ok=false when cache does not exist")
	}

	// 2. Seed fresh cache (< 45s)
	summary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []QuotaBucket{
					{
						BucketID:          "5h",
						RemainingFraction: 0.82,
						ResetTime:         time.Now().Add(2 * time.Hour),
					},
				},
			},
		},
	}
	if err := SaveCachedQuota(pName, summary); err != nil {
		t.Fatalf("SaveCachedQuota error: %v", err)
	}

	details, ok := GetProfileFullQuotaDetailsFast(pName, "gemini-2.5-flash")
	if !ok || details == nil || details.Fraction5H != 0.82 {
		t.Fatalf("expected fresh cache to return 0.82, got ok=%v, details=%+v", ok, details)
	}

	// 3. Fake stale cache (> 45s but < 4 hours)
	pDir, _ := GetProfileDir(pName)
	cachePath := filepath.Join(pDir, quotaCacheFilename)
	cachedData := CachedProfileQuota{
		Summary:   summary,
		UpdatedAt: time.Now().Add(-2 * time.Minute),
	}
	staleBytes, _ := json.Marshal(cachedData)
	_ = os.WriteFile(cachePath, staleBytes, 0600)

	staleDetails, staleOk := GetProfileFullQuotaDetailsFast(pName, "gemini-2.5-flash")
	if !staleOk || staleDetails == nil || staleDetails.Fraction5H != 0.82 {
		t.Fatalf("expected stale cache to return 0.82 fallback, got ok=%v, details=%+v", staleOk, staleDetails)
	}

	// 4. Fake expired cache (> 4 hours, e.g. 5 hours)
	cachedData.UpdatedAt = time.Now().Add(-5 * time.Hour)
	expiredBytes, _ := json.Marshal(cachedData)
	_ = os.WriteFile(cachePath, expiredBytes, 0600)

	// Direct GetCachedQuota check: should return nil, false
	expiredSummary, expiredOk := GetCachedQuota(pName, 4*time.Hour)
	if expiredOk || expiredSummary != nil {
		t.Fatalf("expected cache older than 4 hours to return (nil, false), got ok=%v, summary=%+v", expiredOk, expiredSummary)
	}

	// Fast fallback check: should return nil, false (not using 5-hour expired cache)
	expDetails, expOk := GetProfileFullQuotaDetailsFast(pName, "gemini-2.5-flash")
	if expOk || expDetails != nil {
		t.Fatalf("expected cache older than 4 hours to NOT be used as fallback, got ok=%v, details=%+v", expOk, expDetails)
	}
}

func TestEffectiveRemainingFraction(t *testing.T) {
	past := time.Now().Add(-30 * time.Minute)
	future := time.Now().Add(2 * time.Hour)

	cases := []struct {
		name     string
		fraction float64
		reset    time.Time
		want     float64
	}{
		{"expired window reads as full", 0.3, past, 1.0},
		{"live window untouched", 0.3, future, 0.3},
		{"unknown fraction untouched", -1.0, past, -1.0},
		{"already full untouched", 1.0, past, 1.0},
		{"zero reset time untouched", 0.3, time.Time{}, 0.3},
		{"zero fraction with future reset untouched", 0.0, future, 0.0},
	}
	for _, c := range cases {
		if got := EffectiveRemainingFraction(c.fraction, c.reset); got != c.want {
			t.Errorf("%s: EffectiveRemainingFraction(%v, %v) = %v, want %v", c.name, c.fraction, c.reset, got, c.want)
		}
	}
}

func TestExtractModelQuotaDetailsStaleWindow(t *testing.T) {
	// The user-visible stale path: a cached snapshot fetched before the window
	// boundary (5h reset passed, stored fraction still pre-reset). Reading it
	// back through the cache layer must surface 100% (window refreshed)
	// instead of the stale percentage, while the weekly window stays live.
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	pName := "work"
	if _, err := Create(pName); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	summary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Description: "gemini-2.5-pro, gemini-2.5-flash",
				Buckets: []QuotaBucket{
					{
						BucketID:          "5h",
						RemainingFraction: 0.30,
						ResetTime:         time.Now().Add(-30 * time.Minute),
					},
					{
						BucketID:          "weekly",
						RemainingFraction: 0.80,
						ResetTime:         time.Now().Add(48 * time.Hour),
					},
				},
			},
		},
	}
	if err := SaveCachedQuota(pName, summary); err != nil {
		t.Fatalf("SaveCachedQuota failed: %v", err)
	}

	details, ok := GetProfileFullQuotaDetailsFast(pName, "gemini-2.5-flash")
	if !ok || details == nil {
		t.Fatalf("expected details from stale cache, got ok=%v", ok)
	}
	if details.Fraction5H != 1.0 {
		t.Errorf("expired 5h window should read 100%%, got %v", details.Fraction5H)
	}
	if details.ResetStr5H != "-" {
		t.Errorf("full bucket should show no reset timer, got %q", details.ResetStr5H)
	}
	if details.CompactReset5H != "" {
		t.Errorf("full bucket should have empty compact reset, got %q", details.CompactReset5H)
	}
	if details.FractionWeekly != 0.80 {
		t.Errorf("live weekly window must stay untouched, got %v", details.FractionWeekly)
	}

	// Raw extraction (e.g. over a live fetch) consumes stored values as-is —
	// the staleness rule belongs to the cache layer, not to live server data.
	raw := ExtractModelQuotaDetails(summary, "gemini-2.5-flash")
	if raw == nil || raw.Fraction5H != 0.30 {
		t.Errorf("raw extraction must not normalize live summaries, got %+v", raw)
	}
}

func TestGetCachedQuotaNormalizesExpiredWindows(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	pName := "work"
	if _, err := Create(pName); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	summary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []QuotaBucket{
					{BucketID: "5h", RemainingFraction: 0.30, ResetTime: time.Now().Add(-30 * time.Minute)},
					{BucketID: "weekly", RemainingFraction: 0.80, ResetTime: time.Now().Add(48 * time.Hour)},
				},
			},
		},
	}
	if err := SaveCachedQuota(pName, summary); err != nil {
		t.Fatalf("SaveCachedQuota failed: %v", err)
	}

	cached, ok := GetCachedQuota(pName, 4*time.Hour)
	if !ok || cached == nil {
		t.Fatalf("expected cached summary, got ok=%v", ok)
	}
	b := cached.Groups[0].Buckets[0]
	if b.RemainingFraction != 1.0 {
		t.Errorf("expired cached window should read 100%%, got %v", b.RemainingFraction)
	}
	w := cached.Groups[0].Buckets[1]
	if w.RemainingFraction != 0.80 {
		t.Errorf("live cached window untouched, got %v", w.RemainingFraction)
	}

	// The write path must see stored values, not derived ones, so normalized
	// numbers never get re-persisted as if they were raw server data.
	raw, ok := getCachedQuotaRaw(pName, 4*time.Hour)
	if !ok {
		t.Fatalf("expected raw cached summary, got ok=%v", ok)
	}
	if raw.Groups[0].Buckets[0].RemainingFraction != 0.30 {
		t.Errorf("raw cache must stay untouched, got %v", raw.Groups[0].Buckets[0].RemainingFraction)
	}
}

func TestNormalizeTierLabel(t *testing.T) {
	tests := []struct {
		name        string
		paidTier    *CodeAssistTier
		currentTier *CodeAssistTier
		want        string
	}{
		{
			name:        "free starter quota",
			paidTier:    &CodeAssistTier{ID: "free-tier", Name: "Antigravity Starter Quota"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Free",
		},
		{
			name:        "pro trial",
			paidTier:    &CodeAssistTier{ID: "g1-pro-tier", Name: "Google AI Pro · Trial"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Pro Trial",
		},
		{
			name:        "paid pro",
			paidTier:    &CodeAssistTier{ID: "g1-pro-tier", Name: "Google AI Pro"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Pro",
		},
		{
			name:        "paid ultra",
			paidTier:    &CodeAssistTier{ID: "g1-ultra-tier", Name: "Google AI Ultra"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Ultra",
		},
		{
			name:        "ultra trial",
			paidTier:    &CodeAssistTier{ID: "g1-ultra-tier", Name: "Google AI Ultra · Trial"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Ultra Trial",
		},
		{
			name:        "enterprise",
			paidTier:    &CodeAssistTier{ID: "enterprise-tier", Name: "Google AI Enterprise"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Enterprise",
		},
		{
			name:        "standard",
			paidTier:    &CodeAssistTier{ID: "standard-tier", Name: "Antigravity"},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Standard",
		},
		{
			name:        "description upsell does not misclassify free tier",
			paidTier:    &CodeAssistTier{ID: "free-tier", Name: "Antigravity Starter Quota", Description: "Start a trial or upgrade to Google AI Ultra for higher limits."},
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Free",
		},
		{
			name:        "fallback to currentTier when paidTier nil",
			paidTier:    nil,
			currentTier: &CodeAssistTier{ID: "free-tier", Name: "Antigravity"},
			want:        "Free",
		},
		{
			name: "nil both",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeTierLabel(tc.paidTier, tc.currentTier); got != tc.want {
				t.Errorf("NormalizeTierLabel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchProfileTier_CacheAndFingerprint(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("work")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	writeToken := func(accessTok, refreshTok string) {
		var tok OAuthToken
		tok.Token.AccessToken = accessTok
		tok.Token.RefreshToken = refreshTok
		tok.Token.Expiry = time.Now().Add(1 * time.Hour)
		raw, _ := json.Marshal(tok)
		if err := WriteTokenToProfile(profDir, string(raw)); err != nil {
			t.Fatalf("WriteTokenToProfile failed: %v", err)
		}
	}
	writeToken("access-1", "refresh-1")

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"cloudaicompanionProject": "proj-123",
			"currentTier": {"id": "free-tier", "name": "Antigravity"},
			"paidTier": {"id": "g1-pro-tier", "name": "Google AI Pro · Trial"}
		}`))
	}))
	defer srv.Close()

	origURL := loadCodeAssistURL
	loadCodeAssistURL = srv.URL
	t.Cleanup(func() { loadCodeAssistURL = origURL })

	tier, err := FetchProfileTier(context.Background(), "work")
	if err != nil {
		t.Fatalf("FetchProfileTier failed: %v", err)
	}
	if tier != "Pro Trial" {
		t.Errorf("expected tier 'Pro Trial', got %q", tier)
	}
	if calls != 1 {
		t.Errorf("expected 1 HTTP call, got %d", calls)
	}

	// Second call hits cache -> zero extra HTTP calls
	tier2, err := FetchProfileTier(context.Background(), "work")
	if err != nil || tier2 != "Pro Trial" || calls != 1 {
		t.Errorf("expected cached 'Pro Trial' with 1 total call, got %q (err=%v, calls=%d)", tier2, err, calls)
	}

	// Periodic access-token refresh (same refresh token) preserves tier cache
	writeToken("access-2", "refresh-1")
	if got, ok := GetCachedTier("work", 0); !ok || got != "Pro Trial" {
		t.Errorf("expected GetCachedTier to survive access-token-only refresh, got %q (ok=%v)", got, ok)
	}

	// Account switch / refresh-token rotation invalidates tier cache fingerprint
	writeToken("access-3", "refresh-2")
	if _, ok := GetCachedTier("work", 0); ok {
		t.Errorf("expected GetCachedTier to invalidate after refresh-token change")
	}
}

func TestUnifiedOAuthTokenRoundTripAndEmailFastPath(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("uni-email")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	raw := `{"token":{"access_token":"acc-uni","token_type":"Bearer","refresh_token":"ref-uni","expiry":"2099-01-01T00:00:00Z"},"auth_method":"consumer","unified":true,"id_token_email":"tammy@example.com"}`
	if err := WriteTokenToProfile(profDir, raw); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	// Verify OAuthToken round-trip preserves unified and id_token_email
	tok, err := ReadToken("uni-email")
	if err != nil {
		t.Fatalf("ReadToken failed: %v", err)
	}
	if !tok.Unified || tok.IDTokenEmail != "tammy@example.com" || tok.AuthMethod != "consumer" {
		t.Fatalf("expected unified metadata preserved, got %+v", tok)
	}
	marshaled, err := json.Marshal(tok)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if !strings.Contains(string(marshaled), `"unified":true`) || !strings.Contains(string(marshaled), `"id_token_email":"tammy@example.com"`) {
		t.Errorf("expected marshaled token to preserve unified and id_token_email, got %s", string(marshaled))
	}

	// FetchProfileEmail should return and cache id_token_email without any network call
	email, err := FetchProfileEmail(context.Background(), "uni-email")
	if err != nil {
		t.Fatalf("FetchProfileEmail failed: %v", err)
	}
	if email != "tammy@example.com" {
		t.Errorf("expected email 'tammy@example.com', got %q", email)
	}
	cached, err := GetCachedEmail("uni-email")
	if err != nil || cached != "tammy@example.com" {
		t.Errorf("expected cached email 'tammy@example.com', got %q (err=%v)", cached, err)
	}
}

func TestFetchProfileTier_UnifiedTokenIgnoresIDTokenEmail(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("uni-tier")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	raw := `{"token":{"access_token":"acc-uni","token_type":"Bearer","refresh_token":"ref-uni","expiry":"2099-01-01T00:00:00Z"},"auth_method":"consumer","unified":true,"id_token_email":"tammy@example.com"}`
	if err := WriteTokenToProfile(profDir, raw); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"cloudaicompanionProject": "proj-uni",
			"currentTier": {"id": "free-tier", "name": "Antigravity"},
			"paidTier": {"id": "g1-pro-tier", "name": "Google AI Pro · Trial"}
		}`))
	}))
	defer srv.Close()

	origURL := loadCodeAssistURL
	loadCodeAssistURL = srv.URL
	t.Cleanup(func() { loadCodeAssistURL = origURL })

	tier, err := FetchProfileTier(context.Background(), "uni-tier")
	if err != nil {
		t.Fatalf("FetchProfileTier failed: %v", err)
	}
	if tier != "Pro Trial" {
		t.Errorf("expected tier 'Pro Trial' (not id_token_email), got %q", tier)
	}
}

func TestFetchQuota_BypassesFreshCacheOnExpiredResetWindow(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("bypass-expired")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-exp","refresh_token":"ref-exp","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	if err := SaveCachedProjectID("bypass-expired", "proj-exp"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	// Cache is brand new (5s old, < 45s TTL) but contains a 5H bucket whose resetTime just passed
	freshExpired := CachedProfileQuota{
		UpdatedAt: time.Now().Add(-5 * time.Second),
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{
							BucketID:          "gemini-5h",
							Window:            "5h",
							RemainingFraction: 0.25,
							ResetTime:         time.Now().Add(-2 * time.Second),
						},
					},
				},
			},
		},
	}
	rawCache, _ := json.Marshal(freshExpired)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawCache, 0600); err != nil {
		t.Fatalf("failed to write fresh expired quota cache: %v", err)
	}

	apiCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{
					"displayName": "Gemini Models",
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 1.0, "resetTime": "2099-01-01T00:00:00Z"}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	summary, err := FetchQuota(context.Background(), "bypass-expired")
	if err != nil {
		t.Fatalf("FetchQuota failed: %v", err)
	}
	if apiCalls != 1 {
		t.Errorf("expected FetchQuota to bypass <45s cache on expired reset window and call API once, got %d", apiCalls)
	}
	if len(summary.Groups) == 0 || len(summary.Groups[0].Buckets) == 0 || summary.Groups[0].Buckets[0].RemainingFraction != 1.0 {
		t.Errorf("expected fresh 1.0 quota from API, got %+v", summary)
	}
}

func TestFetchQuotaFresh_Bypasses45sCache(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("fresh-bypass")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-fresh","refresh_token":"ref-fresh","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	if err := SaveCachedProjectID("fresh-bypass", "proj-fresh"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	// Seed valid cache < 45s old (0.80)
	seedCache := CachedProfileQuota{
		UpdatedAt: time.Now().Add(-5 * time.Second),
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{
							BucketID:          "gemini-5h",
							Window:            "5h",
							RemainingFraction: 0.80,
							ResetTime:         time.Now().Add(3 * time.Hour),
						},
					},
				},
			},
		},
	}
	rawCache, _ := json.Marshal(seedCache)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawCache, 0600); err != nil {
		t.Fatalf("failed to write seed quota cache: %v", err)
	}

	apiCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{
					"displayName": "Gemini Models",
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.65, "resetTime": "2099-01-01T00:00:00Z"}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	// Normal FetchQuota uses 45s cache without API call
	cachedSummary, err := FetchQuota(context.Background(), "fresh-bypass")
	if err != nil {
		t.Fatalf("FetchQuota failed: %v", err)
	}
	if apiCalls != 0 {
		t.Errorf("expected FetchQuota to hit 45s cache with 0 API calls, got %d", apiCalls)
	}
	if cachedSummary.Groups[0].Buckets[0].RemainingFraction != 0.80 {
		t.Errorf("expected cached 0.80, got %v", cachedSummary.Groups[0].Buckets[0].RemainingFraction)
	}

	// FetchQuotaFresh bypasses 45s cache and calls API
	freshDetails, err := GetProfileFullQuotaDetailsForModelFresh(context.Background(), "fresh-bypass", "gemini-4-neon")
	if err != nil {
		t.Fatalf("GetProfileFullQuotaDetailsForModelFresh failed: %v", err)
	}
	if apiCalls != 1 {
		t.Errorf("expected FetchQuotaFresh to call API once, got %d", apiCalls)
	}
	if freshDetails.Fraction5H != 0.65 {
		t.Errorf("expected fresh 0.65 quota from API, got %v", freshDetails.Fraction5H)
	}

	// FastWithTime reflects updated cache and non-zero UpdatedAt
	fastDetails, updatedAt, ok := GetProfileFullQuotaDetailsFastWithTime("fresh-bypass", "gemini-4-neon")
	if !ok || fastDetails == nil || fastDetails.Fraction5H != 0.65 || updatedAt.IsZero() {
		t.Errorf("expected updated fast details 0.65 with non-zero UpdatedAt, got ok=%v details=%+v updatedAt=%v", ok, fastDetails, updatedAt)
	}
}

func TestFetchProfileTier_FallbackToAICodeFetchLicenses(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("tammy-uni")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-uni","token_type":"Bearer","refresh_token":"ref-uni","expiry":%q},"auth_method":"consumer","unified":true,"id_token_email":"tammy@example.com"}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	loadCalls := 0
	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loadCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"allowedTiers": [{"id": "standard-tier", "name": "Antigravity"}],
			"ineligibleTiers": [{"reasonCode": "GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT", "tierId": "free-tier", "tierName": "Antigravity"}],
			"isWorkspaceUser": false
		}`))
	}))
	defer loadSrv.Close()

	licCalls := 0
	licSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		licCalls++
		if r.Method != http.MethodGet {
			t.Errorf("expected GET for fetchLicenses, got %s", r.Method)
		}
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer acc-uni" {
			t.Errorf("expected Bearer acc-uni, got %q", gotAuth)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"licenses": [
				{"userTier": "free-tier", "tierDisplayName": "Antigravity Starter Quota"},
				{"userTier": "g1-pro-tier", "tierDisplayName": "Google AI Pro"}
			]
		}`))
	}))
	defer licSrv.Close()

	origLoad := loadCodeAssistURL
	origLic := fetchLicensesURL
	loadCodeAssistURL = loadSrv.URL
	fetchLicensesURL = licSrv.URL
	t.Cleanup(func() {
		loadCodeAssistURL = origLoad
		fetchLicensesURL = origLic
	})

	tier, err := FetchProfileTier(context.Background(), "tammy-uni")
	if err != nil {
		t.Fatalf("FetchProfileTier failed: %v", err)
	}
	if tier != "Pro" {
		t.Fatalf("expected tier 'Pro', got %q", tier)
	}
	if loadCalls != 1 || licCalls != 1 {
		t.Errorf("expected 1 loadCodeAssist + 1 fetchLicenses call, got load=%d lic=%d", loadCalls, licCalls)
	}

	// Second call must hit tier_cache.json with zero HTTP requests
	tier2, err := FetchProfileTier(context.Background(), "tammy-uni")
	if err != nil || tier2 != "Pro" || loadCalls != 1 || licCalls != 1 {
		t.Errorf("expected cached 'Pro' with no extra HTTP calls, got %q (err=%v, load=%d, lic=%d)", tier2, err, loadCalls, licCalls)
	}
}

func TestFetchProfileTier_LoadCodeAssistTakesPrecedenceOverAICode(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("legacy-trial")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-leg","refresh_token":"ref-leg","expiry":%q}}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"cloudaicompanionProject": "aicode-consumers",
			"currentTier": {"id": "free-tier", "name": "Antigravity"},
			"paidTier": {"id": "g1-pro-tier", "name": "Google AI Pro · Trial"}
		}`))
	}))
	defer loadSrv.Close()

	licCalls := 0
	licSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		licCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`))
	}))
	defer licSrv.Close()

	origLoad := loadCodeAssistURL
	origLic := fetchLicensesURL
	loadCodeAssistURL = loadSrv.URL
	fetchLicensesURL = licSrv.URL
	t.Cleanup(func() {
		loadCodeAssistURL = origLoad
		fetchLicensesURL = origLic
	})

	tier, err := FetchProfileTier(context.Background(), "legacy-trial")
	if err != nil {
		t.Fatalf("FetchProfileTier failed: %v", err)
	}
	if tier != "Pro Trial" {
		t.Errorf("expected 'Pro Trial' from loadCodeAssist, got %q", tier)
	}
	if licCalls != 0 {
		t.Errorf("expected fetchLicenses not to be called when loadCodeAssist provides tier, got %d", licCalls)
	}
}

func TestFetchQuota_CachesTierFromAICodeWithoutRepeatingWhenCached(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("tammy-quota-tier")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-q","refresh_token":"ref-q","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	loadCalls := 0
	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loadCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ineligibleTiers":[{"reasonCode":"GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT","tierId":"free-tier"}]}`))
	}))
	defer loadSrv.Close()

	licCalls := 0
	licSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		licCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`))
	}))
	defer licSrv.Close()

	origLoad := loadCodeAssistURL
	origLic := fetchLicensesURL
	loadCodeAssistURL = loadSrv.URL
	fetchLicensesURL = licSrv.URL
	t.Cleanup(func() {
		loadCodeAssistURL = origLoad
		fetchLicensesURL = origLic
	})

	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		return ParseAgyUsageOutput("Gemini Models\tWeekly Limit Remaining\t88%\t2099-01-01T00:00:00Z\nGemini Models\tFive Hour Limit Remaining\t95%\t2099-01-01T00:00:00Z\n"), nil
	}))

	if _, err := FetchQuotaFresh(context.Background(), "tammy-quota-tier"); err != nil {
		t.Fatalf("FetchQuotaFresh (1) failed: %v", err)
	}
	if gotTier, ok := GetCachedTier("tammy-quota-tier", TierCacheTTL); !ok || gotTier != "Pro" {
		t.Fatalf("expected cached tier 'Pro', got %q (ok=%v)", gotTier, ok)
	}
	if loadCalls != 1 || licCalls != 1 {
		t.Fatalf("expected 1 loadCodeAssist + 1 fetchLicenses call, got load=%d lic=%d", loadCalls, licCalls)
	}

	// Second FetchQuotaFresh bypasses 45s quota cache, but negative project cache + fresh tier cache
	// must skip both loadCodeAssist and fetchLicenses.
	if _, err := FetchQuotaFresh(context.Background(), "tammy-quota-tier"); err != nil {
		t.Fatalf("FetchQuotaFresh (2) failed: %v", err)
	}
	if loadCalls != 1 || licCalls != 1 {
		t.Errorf("expected negative project cache and fresh tier cache to skip extra HTTP calls, got load=%d lic=%d", loadCalls, licCalls)
	}

	// Rotating refresh_token invalidates no_project_cache.json and re-probes loadCodeAssist
	tokJSON2 := fmt.Sprintf(`{"token":{"access_token":"acc-q2","refresh_token":"ref-q2","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON2); err != nil {
		t.Fatalf("WriteTokenToProfile(2) failed: %v", err)
	}
	if _, err := FetchQuotaFresh(context.Background(), "tammy-quota-tier"); err != nil {
		t.Fatalf("FetchQuotaFresh (3) failed: %v", err)
	}
	if loadCalls != 2 || licCalls != 2 {
		t.Errorf("expected refresh_token change to invalidate caches and re-probe once, got load=%d lic=%d", loadCalls, licCalls)
	}
}

func TestFetchProfileTier_RetriesRefreshWhenAICodeReturns401(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create("tammy-401-lic")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"stale-acc","refresh_token":"ref-401","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ineligibleTiers":[{"reasonCode":"GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT","tierId":"free-tier"}]}`))
	}))
	defer loadSrv.Close()

	licCalls := 0
	licSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		licCalls++
		if r.Header.Get("Authorization") != "Bearer fresh-acc" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`))
	}))
	defer licSrv.Close()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-acc","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer oauthSrv.Close()

	origLoad := loadCodeAssistURL
	origLic := fetchLicensesURL
	origOAuth := oauthTokenURL
	loadCodeAssistURL = loadSrv.URL
	fetchLicensesURL = licSrv.URL
	oauthTokenURL = oauthSrv.URL
	t.Cleanup(func() {
		loadCodeAssistURL = origLoad
		fetchLicensesURL = origLic
		oauthTokenURL = origOAuth
	})

	tier, err := FetchProfileTier(context.Background(), "tammy-401-lic")
	if err != nil {
		t.Fatalf("FetchProfileTier failed: %v", err)
	}
	if tier != "Pro" || licCalls != 2 {
		t.Errorf("expected 'Pro' after 1 retry (2 fetchLicenses calls), got %q (licCalls=%d)", tier, licCalls)
	}
}

func TestRefreshToken_UnifiedAndLegacyCredentials(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	legacyCID, legacySec := getOAuthCredentials()
	uniCID, uniSec := getUnifiedOAuthCredentials()
	if legacyCID == "" || legacySec == "" || uniCID == "" || uniSec == "" || legacyCID == uniCID {
		t.Fatalf("expected distinct non-empty legacy and unified OAuth credentials")
	}

	uniDir, err := Create("uni-refresh")
	if err != nil {
		t.Fatalf("Create(uni-refresh) failed: %v", err)
	}
	if err := WriteTokenToProfile(uniDir, `{"token":{"access_token":"old-uni","token_type":"Bearer","refresh_token":"ref-uni","expiry":"2020-01-01T00:00:00Z"},"auth_method":"consumer","unified":true,"id_token_email":"tammy@example.com"}`); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	legDir, err := Create("leg-refresh")
	if err != nil {
		t.Fatalf("Create(leg-refresh) failed: %v", err)
	}
	if err := WriteTokenToProfile(legDir, `{"token":{"access_token":"old-leg","token_type":"Bearer","refresh_token":"ref-leg","expiry":"2020-01-01T00:00:00Z"}}`); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	fbDir, err := Create("fb-refresh")
	if err != nil {
		t.Fatalf("Create(fb-refresh) failed: %v", err)
	}
	// Stored without unified flag, but server only accepts unified client for ref-fb
	if err := WriteTokenToProfile(fbDir, `{"token":{"access_token":"old-fb","token_type":"Bearer","refresh_token":"ref-fb","expiry":"2020-01-01T00:00:00Z"}}`); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	revokedDir, err := Create("revoked-refresh")
	if err != nil {
		t.Fatalf("Create(revoked-refresh) failed: %v", err)
	}
	if err := WriteTokenToProfile(revokedDir, `{"token":{"access_token":"old-rev","refresh_token":"ref-rev","expiry":"2020-01-01T00:00:00Z"},"unified":true}`); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}

	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm failed: %v", err)
		}
		cid := r.FormValue("client_id")
		csec := r.FormValue("client_secret")
		rt := r.FormValue("refresh_token")
		calls = append(calls, rt+":"+cid)

		w.Header().Set("Content-Type", "application/json")
		switch rt {
		case "ref-uni":
			if cid != uniCID || csec != uniSec {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized_client"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"new-uni","expires_in":3600,"token_type":"Bearer"}`))
		case "ref-leg":
			if cid != legacyCID || csec != legacySec {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized_client"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"new-leg","expires_in":3600,"token_type":"Bearer"}`))
		case "ref-fb":
			if cid != uniCID || csec != uniSec {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized_client","error_description":"Unauthorized"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"new-fb","expires_in":3600,"token_type":"Bearer"}`))
		case "ref-rev":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		}
	}))
	defer srv.Close()

	origTokenURL := oauthTokenURL
	oauthTokenURL = srv.URL
	t.Cleanup(func() { oauthTokenURL = origTokenURL })

	// 1. Unified token uses unified credentials directly in 1 call and preserves unified metadata
	if err := RefreshToken(context.Background(), "uni-refresh"); err != nil {
		t.Fatalf("RefreshToken(uni-refresh) failed: %v", err)
	}
	gotUni, err := ReadToken("uni-refresh")
	if err != nil || gotUni.Token.AccessToken != "new-uni" || !gotUni.Unified || gotUni.IDTokenEmail != "tammy@example.com" {
		t.Fatalf("unexpected refreshed unified token: %+v (err=%v)", gotUni, err)
	}
	if len(calls) != 1 || calls[0] != "ref-uni:"+uniCID {
		t.Errorf("expected single unified credential request, got %v", calls)
	}

	// 2. Legacy token uses legacy credentials directly
	calls = nil
	if err := RefreshToken(context.Background(), "leg-refresh"); err != nil {
		t.Fatalf("RefreshToken(leg-refresh) failed: %v", err)
	}
	gotLeg, err := ReadToken("leg-refresh")
	if err != nil || gotLeg.Token.AccessToken != "new-leg" {
		t.Fatalf("unexpected refreshed legacy token: %+v (err=%v)", gotLeg, err)
	}
	if len(calls) != 1 || calls[0] != "ref-leg:"+legacyCID {
		t.Errorf("expected single legacy credential request, got %v", calls)
	}

	// 3. Mismatched client falls back on unauthorized_client
	calls = nil
	if err := RefreshToken(context.Background(), "fb-refresh"); err != nil {
		t.Fatalf("RefreshToken(fb-refresh) failed: %v", err)
	}
	gotFB, err := ReadToken("fb-refresh")
	if err != nil || gotFB.Token.AccessToken != "new-fb" {
		t.Fatalf("unexpected refreshed fallback token: %+v (err=%v)", gotFB, err)
	}
	if len(calls) != 2 || calls[0] != "ref-fb:"+legacyCID || calls[1] != "ref-fb:"+uniCID {
		t.Errorf("expected legacy->unified fallback sequence, got %v", calls)
	}

	// 4. invalid_grant returns ErrUnauthenticated immediately without fallback
	calls = nil
	if err := RefreshToken(context.Background(), "revoked-refresh"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated, got %v", err)
	}
	if len(calls) != 1 {
		t.Errorf("expected no fallback on invalid_grant, got %d calls: %v", len(calls), calls)
	}
}

func TestCollectProfileQuotaInfoFresh_BypassesCache(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profName := "fresh-collect"
	profDir, err := Create(profName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-fc","refresh_token":"ref-fc","expiry":%q},"unified":true,"id_token_email":"fc@example.com"}`,
		time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	_ = SaveCachedProjectID(profName, "proj-fc")
	_ = SaveCachedTier(profName, &ProfileTierInfo{Label: "Pro"})
	_ = SaveCachedEmail(profName, "fc@example.com")

	// Seed a very recent quota_cache.json (< 45s) with stale fraction 0.80
	if err := SaveCachedQuota(profName, &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Gemini Models",
			Buckets: []QuotaBucket{
				{Window: "5h", RemainingFraction: 0.80, ResetTime: time.Now().Add(2 * time.Hour)},
			},
		}},
	}); err != nil {
		t.Fatalf("SaveCachedQuota failed: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"window":"5h","remainingFraction":0.35,"resetTime":"` + time.Now().Add(2*time.Hour).UTC().Format(time.RFC3339) + `"}]}]}`))
	}))
	defer srv.Close()

	origURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origURL })

	// Non-fresh CollectProfileQuotaInfo hits 45s cache (0.80)
	cachedInfo := CollectProfileQuotaInfo(context.Background(), profName, false)
	if cachedInfo.Quota == nil || len(cachedInfo.Quota.Groups) == 0 || cachedInfo.Quota.Groups[0].Buckets[0].RemainingFraction != 0.80 {
		t.Fatalf("expected cached quota 0.80, got %+v", cachedInfo.Quota)
	}

	// Fresh CollectProfileQuotaInfoFresh bypasses 45s cache and retrieves live 0.35
	freshInfo := CollectProfileQuotaInfoFresh(context.Background(), profName, false)
	if !freshInfo.Active || freshInfo.Quota == nil || len(freshInfo.Quota.Groups) == 0 {
		t.Fatalf("expected active fresh quota, got %+v", freshInfo)
	}
	if got := freshInfo.Quota.Groups[0].Buckets[0].RemainingFraction; got != 0.35 {
		t.Errorf("expected fresh remainingFraction 0.35, got %v", got)
	}
}

func TestFetchQuotaFresh_DoesNotMaskUnauthenticatedWithStaleCache(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profName := "unauth-stale"
	profDir, err := Create(profName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"bad-acc","refresh_token":"bad-ref","expiry":%q},"unified":true}`,
		time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	_ = SaveCachedProjectID(profName, "proj-401")
	_ = SaveCachedTier(profName, &ProfileTierInfo{Label: "Pro"})
	_ = SaveCachedQuota(profName, &QuotaSummary{
		Groups: []QuotaGroup{{
			DisplayName: "Gemini Models",
			Buckets:     []QuotaBucket{{Window: "5h", RemainingFraction: 0.90, ResetTime: time.Now().Add(2 * time.Hour)}},
		}},
	})

	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
	}))
	defer quotaSrv.Close()

	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
	}))
	defer loadSrv.Close()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer oauthSrv.Close()

	origQ, origL, origO := retrieveUserQuotaSummaryURL, loadCodeAssistURL, oauthTokenURL
	retrieveUserQuotaSummaryURL, loadCodeAssistURL, oauthTokenURL = quotaSrv.URL, loadSrv.URL, oauthSrv.URL
	t.Cleanup(func() {
		retrieveUserQuotaSummaryURL, loadCodeAssistURL, oauthTokenURL = origQ, origL, origO
	})

	if _, err := FetchQuotaFresh(context.Background(), profName); err == nil || !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated when upstream returns 401/invalid_grant despite stale cache, got %v", err)
	}
}

// BenchmarkNormalizeQuotaSummary measures the quota staleness pass on a
// two-bucket summary (the shape every cached profile carries).
func BenchmarkNormalizeQuotaSummary(b *testing.B) {
	summary := &QuotaSummary{Groups: []QuotaGroup{{
		Buckets: []QuotaBucket{
			{RemainingFraction: 0.5, ResetTime: time.Now().Add(time.Hour)},
			{RemainingFraction: 0.3, ResetTime: time.Now().Add(-time.Hour)},
		},
	}}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		NormalizeQuotaSummary(summary)
	}
}
