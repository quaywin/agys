package profile

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setupQuotaCLITestProfile(t *testing.T, name string) string {
	t.Helper()
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	profDir, err := Create(name)
	if err != nil {
		t.Fatalf("Create(%q) failed: %v", name, err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-%s","refresh_token":"ref-%s","expiry":%q},"unified":true}`,
		name, name, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	return profDir
}

func TestParseAgyUsageOutput(t *testing.T) {
	// 1. Non-TTY TSV format (including trailing empty reset timestamp)
	tsv := "" +
		"Gemini Models\tWeekly Limit Remaining\t81%\t2026-12-19T14:31:04Z\n" +
		"Gemini Models\tFive Hour Limit Remaining\t86%\t2026-12-13T04:54:45Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t100%\t\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\t100%\t\n"

	parsed := ParseAgyUsageOutput(tsv)
	if parsed == nil || len(parsed.Groups) != 2 {
		t.Fatalf("expected 2 groups from TSV output, got %+v", parsed)
	}
	details := ExtractModelQuotaDetails(parsed, "gemini-4-hydrogen")
	if details == nil {
		t.Fatalf("expected Gemini quota details extracted")
	}
	if details.Fraction5H != 0.86 || details.FractionWeekly != 0.81 {
		t.Errorf("unexpected Gemini fractions: 5h=%v weekly=%v", details.Fraction5H, details.FractionWeekly)
	}
	if details.ResetTime5H.IsZero() || details.ResetTimeWeekly.IsZero() {
		t.Errorf("expected parsed reset times, got 5h=%v weekly=%v", details.ResetTime5H, details.ResetTimeWeekly)
	}

	details3P := ExtractModelQuotaDetails(parsed, "claude-opus-5-5")
	if details3P == nil || details3P.Fraction5H != 1.0 || details3P.FractionWeekly != 1.0 {
		t.Errorf("expected 3P 1.0/1.0, got %+v", details3P)
	}

	// 2. TTY spinner + ANSI CSI + space-aligned +07 format
	ttyRaw := "\r\x1b[2K⠋ Fetching usage...\r\x1b[2KQuota:\n" +
		"Gemini Models          Weekly Limit Remaining     83%   2026-12-19 21:31 +07\n" +
		"Gemini Models          Five Hour Limit Remaining  94%   2026-12-13 11:54 +07\n"
	parsedTTY := ParseAgyUsageOutput(ttyRaw)
	if parsedTTY == nil || len(parsedTTY.Groups) != 1 {
		t.Fatalf("expected 1 group from TTY output, got %+v", parsedTTY)
	}
	detailsTTY := ExtractModelQuotaDetails(parsedTTY, "gemini-4-neon")
	if detailsTTY == nil || detailsTTY.Fraction5H != 0.94 || detailsTTY.FractionWeekly != 0.83 {
		t.Errorf("unexpected TTY Gemini fractions: %+v", detailsTTY)
	}
	if detailsTTY.ResetTime5H.IsZero() || detailsTTY.ResetTimeWeekly.IsZero() {
		t.Errorf("expected parsed +07 reset times, got 5h=%v weekly=%v", detailsTTY.ResetTime5H, detailsTTY.ResetTimeWeekly)
	}

	// 3. Sub-percent "<1%" values map cleanly to 0% rather than dropping the row
	subRaw := "Gemini Models\tWeekly Limit Remaining\t<1%\t2026-12-19T14:31:04Z\nGemini Models\tFive Hour Limit Remaining\t100%\t\n"
	parsedSub := ParseAgyUsageOutput(subRaw)
	if parsedSub == nil {
		t.Fatalf("expected <1%% row parsed cleanly")
	}
	subDetails := ExtractModelQuotaDetails(parsedSub, "gemini-4-hydrogen")
	if subDetails == nil || subDetails.FractionWeekly != 0.0 || subDetails.Fraction5H != 1.0 || subDetails.ResetTimeWeekly.IsZero() {
		t.Fatalf("unexpected <1%% details: %+v", subDetails)
	}

	// 4. Empty / unparseable input returns nil
	if got := ParseAgyUsageOutput("\r⠋ Fetching usage...\nQuota:\n"); got != nil {
		t.Errorf("expected nil for header-only output, got %+v", got)
	}
}

func TestMergeQuotaSummaries(t *testing.T) {
	primary := &QuotaSummary{
		Description: "base-desc",
		Groups: []QuotaGroup{
			{
				DisplayName: "Claude and GPT models",
				Buckets: []QuotaBucket{
					{BucketID: "3p-5h", Window: "5h", RemainingFraction: 1.0},
				},
			},
		},
	}
	supplemental := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []QuotaBucket{
					{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.33},
					{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 1.0},
				},
			},
			{
				DisplayName: "Claude and GPT models",
				Buckets: []QuotaBucket{
					{BucketID: "3p-5h", Window: "5h", RemainingFraction: 0.5},
					{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 0.9},
				},
			},
		},
	}

	merged := mergeQuotaSummaries(primary, supplemental)
	if merged == nil || len(merged.Groups) != 2 {
		t.Fatalf("expected 2 merged groups, got %+v", merged)
	}
	// Missing Gemini group must be prepended first
	if merged.Groups[0].DisplayName != "Gemini Models" {
		t.Errorf("expected Gemini Models prepended at index 0, got %q", merged.Groups[0].DisplayName)
	}
	// Primary 3P 5h (1.0) must NOT be overwritten, while missing 3P weekly (0.9) is filled in
	var got3P5H, got3PWK float64
	for _, b := range merged.Groups[1].Buckets {
		if b.Window == "5h" {
			got3P5H = b.RemainingFraction
		}
		if b.Window == "weekly" {
			got3PWK = b.RemainingFraction
		}
	}
	if got3P5H != 1.0 || got3PWK != 0.9 {
		t.Errorf("expected primary 3p-5h=1.0 preserved and 3p-weekly=0.9 filled, got 5h=%v wk=%v", got3P5H, got3PWK)
	}
}

func TestFetchQuota_MergesCLIUsageWhenCCPAMissesGemini(t *testing.T) {
	setupQuotaCLITestProfile(t, "pro-aicode")
	if err := SaveCachedProjectID("pro-aicode", "aicode-consumers"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{
					"displayName": "Claude and GPT models",
					"buckets": [
						{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 1.0},
						{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	var cliCalls atomic.Int32
	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		cliCalls.Add(1)
		return ParseAgyUsageOutput("Gemini Models\tWeekly Limit Remaining\t83%\t2099-01-01T00:00:00Z\nGemini Models\tFive Hour Limit Remaining\t94%\t2099-01-01T00:00:00Z\n"), nil
	}))

	summary, err := FetchQuota(context.Background(), "pro-aicode")
	if err != nil {
		t.Fatalf("FetchQuota failed: %v", err)
	}
	if cliCalls.Load() != 1 {
		t.Errorf("expected CLI usage fallback called once, got %d", cliCalls.Load())
	}
	details := ExtractModelQuotaDetails(summary, "gemini-4-hydrogen")
	if details == nil || details.Fraction5H != 0.94 || details.FractionWeekly != 0.83 {
		t.Fatalf("expected merged Gemini details 0.94/0.83, got %+v", details)
	}

	// Confirm merged summary was saved to cache cleanly
	cached, ok := GetCachedQuota("pro-aicode", time.Minute)
	if !ok || !hasGeminiQuotaGroup(cached) {
		t.Errorf("expected merged Gemini group saved in quota_cache.json, got ok=%v cached=%+v", ok, cached)
	}
}

func TestFetchQuota_PreservesCachedGeminiWhenCLIFallbackFails(t *testing.T) {
	profDir := setupQuotaCLITestProfile(t, "pro-preserve")
	if err := SaveCachedProjectID("pro-preserve", "aicode-consumers"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	// Seed a stale-beyond-45s (<4h) cache containing Gemini Models from statusline/earlier run
	seed := CachedProfileQuota{
		UpdatedAt: time.Now().Add(-5 * time.Minute),
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.72, ResetTime: time.Now().Add(2 * time.Hour)},
						{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.65, ResetTime: time.Now().Add(24 * time.Hour)},
					},
				},
			},
		},
	}
	raw, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), raw, 0600); err != nil {
		t.Fatalf("write seed cache: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{"displayName": "Claude and GPT models", "buckets": [{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0}]}
			]
		}`))
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		return nil, fmt.Errorf("agy usage timed out")
	}))

	summary, err := FetchQuota(context.Background(), "pro-preserve")
	if err != nil {
		t.Fatalf("FetchQuota failed: %v", err)
	}
	details := ExtractModelQuotaDetails(summary, "gemini-4-hydrogen")
	if details == nil || details.Fraction5H != 0.72 || details.FractionWeekly != 0.65 {
		t.Fatalf("expected preserved Gemini cache 0.72/0.65, got %+v", details)
	}

	cached, ok := GetCachedQuota("pro-preserve", time.Minute)
	if !ok || !hasGeminiQuotaGroup(cached) {
		t.Errorf("expected preserved Gemini group retained on disk, got ok=%v cached=%+v", ok, cached)
	}
}

func TestFetchQuota_FallsBackToCLIUsageWhenCCPAProjectEmpty(t *testing.T) {
	setupQuotaCLITestProfile(t, "tammy-no-proj")

	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`)) // empty cloudaicompanionProject
	}))
	defer loadSrv.Close()

	origLoadURL := loadCodeAssistURL
	loadCodeAssistURL = loadSrv.URL
	t.Cleanup(func() { loadCodeAssistURL = origLoadURL })

	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		return ParseAgyUsageOutput("Gemini Models\tWeekly Limit Remaining\t92%\t2099-01-01T00:00:00Z\nGemini Models\tFive Hour Limit Remaining\t100%\t2099-01-01T00:00:00Z\n"), nil
	}))

	summary, err := FetchQuota(context.Background(), "tammy-no-proj")
	if err != nil {
		t.Fatalf("expected CLI fallback to rescue empty projectId, got error: %v", err)
	}
	details := ExtractModelQuotaDetails(summary, "gemini-4-neon")
	if details == nil || details.Fraction5H != 1.0 || details.FractionWeekly != 0.92 {
		t.Fatalf("expected 1.0/0.92 from CLI fallback, got %+v", details)
	}
}

func TestFetchQuota_SkipsCLIFallbackOnUnauthenticated(t *testing.T) {
	setupQuotaCLITestProfile(t, "unauth-prof")
	if err := SaveCachedProjectID("unauth-prof", "proj-unauth"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"invalid token","status":"UNAUTHENTICATED"}}`))
	}))
	defer quotaSrv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = quotaSrv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	var cliCalled atomic.Int32
	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		cliCalled.Add(1)
		return nil, nil
	}))

	if _, err := FetchQuota(context.Background(), "unauth-prof"); err == nil {
		t.Fatalf("expected FetchQuota to fail on 401")
	}
	if cliCalled.Load() != 0 {
		t.Errorf("expected CLI fallback skipped on unauthenticated error, got %d calls", cliCalled.Load())
	}
}

func TestCLIUsageSingleflightDeduplicatesConcurrentCalls(t *testing.T) {
	setupQuotaCLITestProfile(t, "sf-prof")

	var calls atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return ParseAgyUsageOutput("Gemini Models\tFive Hour Limit Remaining\t88%\t\n"), nil
	}))

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := callCLIUsageFallback(context.Background(), "sf-prof")
			if err != nil {
				errs <- err
				return
			}
			if !hasGeminiQuotaGroup(s) {
				errs <- fmt.Errorf("missing Gemini group in %+v", s)
			}
		}()
	}

	<-entered
	// Give remaining workers a moment to block inside singleflight.Do before releasing the first flight.
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent callCLIUsageFallback error: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("expected singleflight to run runner once across %d callers, got %d", workers, calls.Load())
	}
}

func TestFetchQuota_SupplementsFresh3POnlyCacheWithCLIUsage(t *testing.T) {
	profDir := setupQuotaCLITestProfile(t, "fresh-3p-only")
	seed := CachedProfileQuota{
		UpdatedAt: time.Now().Add(-5 * time.Second),
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Claude and GPT models",
					Buckets:     []QuotaBucket{{BucketID: "3p-5h", Window: "5h", RemainingFraction: 1.0}},
				},
			},
		},
	}
	raw, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), raw, 0600); err != nil {
		t.Fatalf("write seed cache: %v", err)
	}

	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		return ParseAgyUsageOutput("Gemini Models\tFive Hour Limit Remaining\t91%\t2099-01-01T00:00:00Z\nGemini Models\tWeekly Limit Remaining\t84%\t2099-01-01T00:00:00Z\n"), nil
	}))

	summary, err := FetchQuota(context.Background(), "fresh-3p-only")
	if err != nil {
		t.Fatalf("FetchQuota failed: %v", err)
	}
	details := ExtractModelQuotaDetails(summary, "gemini-4-hydrogen")
	if details == nil || details.Fraction5H != 0.91 || details.FractionWeekly != 0.84 {
		t.Fatalf("expected supplemented 0.91/0.84 Gemini details, got %+v", details)
	}
}

func TestFetchQuota_ReusesRecentGeminiWithin3MinAndRefreshesAfter(t *testing.T) {
	profDir := setupQuotaCLITestProfile(t, "reuse-ttl")
	if err := SaveCachedProjectID("reuse-ttl", "aicode-consumers"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	geminiUpdated := time.Now().Add(-60 * time.Second).Truncate(time.Second)
	seed := CachedProfileQuota{
		UpdatedAt:       time.Now().Add(-60 * time.Second), // > 45s so CCPA runs
		GeminiUpdatedAt: geminiUpdated,
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.77, ResetTime: time.Now().Add(2 * time.Hour)},
						{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.66, ResetTime: time.Now().Add(24 * time.Hour)},
					},
				},
			},
		},
	}
	raw, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), raw, 0600); err != nil {
		t.Fatalf("write seed cache: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{"displayName": "Claude and GPT models", "buckets": [{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0}]}
			]
		}`))
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	var cliCalls atomic.Int32
	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		cliCalls.Add(1)
		return ParseAgyUsageOutput("Gemini Models\tFive Hour Limit Remaining\t95%\t2099-01-01T00:00:00Z\nGemini Models\tWeekly Limit Remaining\t88%\t2099-01-01T00:00:00Z\n"), nil
	}))

	// 1. Within 3m: CCPA runs but CLI fallback MUST NOT be spawned; Gemini cache & original GeminiUpdatedAt preserved.
	summary1, err := FetchQuota(context.Background(), "reuse-ttl")
	if err != nil {
		t.Fatalf("FetchQuota (within 3m) failed: %v", err)
	}
	if cliCalls.Load() != 0 {
		t.Fatalf("expected 0 CLI fallback calls within 3m reuse TTL, got %d", cliCalls.Load())
	}
	d1 := ExtractModelQuotaDetails(summary1, "gemini-4-hydrogen")
	if d1 == nil || d1.Fraction5H != 0.77 || d1.FractionWeekly != 0.66 {
		t.Fatalf("expected reused Gemini 0.77/0.66, got %+v", d1)
	}
	entry1, ok := getCachedQuotaEntryRaw("reuse-ttl", 0)
	if !ok || !entry1.GeminiUpdatedAt.Equal(geminiUpdated) {
		t.Errorf("expected GeminiUpdatedAt preserved as %v, got %+v", geminiUpdated, entry1)
	}

	// 2. Age GeminiUpdatedAt beyond 3m (and UpdatedAt beyond 45s): CLI fallback MUST run and refresh Gemini!
	entry1.UpdatedAt = time.Now().Add(-60 * time.Second)
	entry1.GeminiUpdatedAt = time.Now().Add(-4 * time.Minute)
	rawAged, _ := json.Marshal(entry1)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawAged, 0600); err != nil {
		t.Fatalf("write aged cache: %v", err)
	}

	summary2, err := FetchQuota(context.Background(), "reuse-ttl")
	if err != nil {
		t.Fatalf("FetchQuota (after 3m) failed: %v", err)
	}
	if cliCalls.Load() != 1 {
		t.Fatalf("expected 1 CLI fallback call after 3m reuse TTL expired, got %d", cliCalls.Load())
	}
	d2 := ExtractModelQuotaDetails(summary2, "gemini-4-hydrogen")
	if d2 == nil || d2.Fraction5H != 0.95 || d2.FractionWeekly != 0.88 {
		t.Fatalf("expected refreshed Gemini 0.95/0.88, got %+v", d2)
	}
}

func TestCLIUsageSingleflight_CancelsOnlyWhenAllWaitersLeave(t *testing.T) {
	setupQuotaCLITestProfile(t, "sf-cancel")

	// Case A: sole waiter cancels -> runner ctx cancelled promptly
	runnerStartedA := make(chan struct{})
	runnerCancelledA := make(chan struct{})
	restoreA := setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		close(runnerStartedA)
		<-ctx.Done()
		close(runnerCancelledA)
		return nil, ctx.Err()
	})

	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan error, 1)
	go func() {
		_, err := callCLIUsageFallback(ctxA, "sf-cancel")
		doneA <- err
	}()
	<-runnerStartedA
	cancelA()

	select {
	case err := <-doneA:
		if err == nil {
			t.Fatalf("expected cancellation error")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for cancelled sole waiter")
	}
	select {
	case <-runnerCancelledA:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected runner ctx cancelled when sole waiter left")
	}
	restoreA()

	// Case B: 2 waiters; waiter 1 cancels while waiter 2 stays -> runner must NOT cancel and waiter 2 succeeds
	runnerStartedB := make(chan struct{})
	releaseRunnerB := make(chan struct{})
	var sawRunnerCancel atomic.Bool
	restoreB := setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		close(runnerStartedB)
		select {
		case <-releaseRunnerB:
			return ParseAgyUsageOutput("Gemini Models\tFive Hour Limit Remaining\t89%\t\n"), nil
		case <-ctx.Done():
			sawRunnerCancel.Store(true)
			return nil, ctx.Err()
		}
	})
	defer restoreB()

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()

	res1 := make(chan error, 1)
	res2 := make(chan *QuotaSummary, 1)
	go func() {
		_, err := callCLIUsageFallback(ctx1, "sf-cancel-2")
		res1 <- err
	}()
	<-runnerStartedB
	go func() {
		s, _ := callCLIUsageFallback(ctx2, "sf-cancel-2")
		res2 <- s
	}()

	// Give waiter 2 a brief moment to register under singleflight lock, then cancel waiter 1.
	time.Sleep(25 * time.Millisecond)
	cancel1()
	<-res1
	close(releaseRunnerB)

	select {
	case s := <-res2:
		if s == nil || !hasGeminiQuotaGroup(s) {
			t.Fatalf("expected waiter 2 to receive valid Gemini quota summary, got %+v", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for waiter 2")
	}
	if sawRunnerCancel.Load() {
		t.Errorf("runner must not cancel while waiter 2 is still waiting")
	}
}

func TestPrepareIsolatedAgyUsageHome_StripsMCPHooksAndLogs(t *testing.T) {
	profDir := setupQuotaCLITestProfile(t, "iso-usage")

	write := func(rel, content string) {
		full := filepath.Join(profDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	write(filepath.Join(".gemini", "config", "mcp_config.json"), `{"mcpServers":{"flow":{"command":"node"},"trading":{"url":"https://example.com"}}}`)
	write(filepath.Join(".gemini", "config", "hooks.json"), `{"herdr":{"PreInvocation":[]}}`)
	write(filepath.Join(".gemini", "antigravity-cli", "settings.json"), `{"model":"gemini-4-hydrogen"}`)
	write(filepath.Join(".gemini", "antigravity-unified-session"), "")
	write(filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token-unified-session"), "")
	write(filepath.Join(".gemini", "installation_id"), "inst-123")
	write(filepath.Join(".gemini", "antigravity-cli", "antigravity_state.pbtxt"), "state: ok")
	write(filepath.Join(".gemini", "antigravity-cli", "log", "cli-old.log"), "noise")

	tmpHome, cleanup, err := prepareIsolatedAgyUsageHome(profDir)
	if err != nil {
		t.Fatalf("prepareIsolatedAgyUsageHome failed: %v", err)
	}

	assertContent := func(rel, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(tmpHome, rel))
		if err != nil {
			t.Fatalf("expected %s in isolated dir: %v", rel, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", rel, string(got), want)
		}
	}

	assertContent(filepath.Join(".gemini", "config", "mcp_config.json"), "{\"mcpServers\":{}}\n")
	assertContent(filepath.Join(".gemini", "config", "hooks.json"), "{}\n")
	assertContent(filepath.Join(".gemini", "antigravity-cli", "settings.json"), "{}\n")
	assertContent(filepath.Join(".gemini", "installation_id"), "inst-123")
	assertContent(filepath.Join(".gemini", "antigravity-cli", "antigravity_state.pbtxt"), "state: ok")

	for _, marker := range []string{
		filepath.Join(".gemini", "antigravity-unified-session"),
		filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token-unified-session"),
		filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token-unified"),
	} {
		if _, err := os.Stat(filepath.Join(tmpHome, marker)); err != nil {
			t.Errorf("expected %s copied into isolated dir: %v", marker, err)
		}
	}

	if _, err := os.Stat(filepath.Join(tmpHome, ".gemini", "antigravity-cli", "log", "cli-old.log")); !os.IsNotExist(err) {
		t.Errorf("expected log files excluded from isolated dir")
	}

	cleanup()
	if _, err := os.Stat(tmpHome); !os.IsNotExist(err) {
		t.Errorf("expected cleanup to remove isolated dir %s", tmpHome)
	}
}

func TestFetchQuota_ReusesRecentGeminiOnEmptyProjectWithin3MinAndRefreshesAfter(t *testing.T) {
	profDir := setupQuotaCLITestProfile(t, "tammy-reuse-ttl")

	geminiUpdated := time.Now().Add(-60 * time.Second).Truncate(time.Second)
	seed := CachedProfileQuota{
		UpdatedAt:       time.Now().Add(-60 * time.Second), // > 45s so fast-path misses
		GeminiUpdatedAt: geminiUpdated,
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.77, ResetTime: time.Now().Add(2 * time.Hour)},
						{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.66, ResetTime: time.Now().Add(24 * time.Hour)},
					},
				},
			},
		},
	}
	raw, _ := json.Marshal(seed)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), raw, 0600); err != nil {
		t.Fatalf("write seed cache: %v", err)
	}

	loadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`)) // empty cloudaicompanionProject
	}))
	defer loadSrv.Close()

	origLoadURL := loadCodeAssistURL
	loadCodeAssistURL = loadSrv.URL
	t.Cleanup(func() { loadCodeAssistURL = origLoadURL })

	var cliCalls atomic.Int32
	t.Cleanup(setCLIUsageFallbackForTest(func(ctx context.Context, profileName string) (*QuotaSummary, error) {
		cliCalls.Add(1)
		return ParseAgyUsageOutput("Gemini Models\tFive Hour Limit Remaining\t95%\t2099-01-01T00:00:00Z\nGemini Models\tWeekly Limit Remaining\t88%\t2099-01-01T00:00:00Z\n"), nil
	}))

	// 1. Within 3m: empty projectId MUST reuse recent Gemini cache without spawning `agy usage`.
	s1, err := FetchQuota(context.Background(), "tammy-reuse-ttl")
	if err != nil {
		t.Fatalf("FetchQuota (within 3m) failed: %v", err)
	}
	if cliCalls.Load() != 0 {
		t.Fatalf("expected 0 CLI fallback calls within 3m reuse TTL on empty projectId, got %d", cliCalls.Load())
	}
	d1 := ExtractModelQuotaDetails(s1, "gemini-4-neon")
	if d1 == nil || d1.Fraction5H != 0.77 || d1.FractionWeekly != 0.66 {
		t.Fatalf("expected reused Gemini 0.77/0.66, got %+v", d1)
	}

	// 2. FetchQuotaFresh bypasses the 3m reuse TTL and refreshes via CLI fallback.
	s2, err := FetchQuotaFresh(context.Background(), "tammy-reuse-ttl")
	if err != nil {
		t.Fatalf("FetchQuotaFresh failed: %v", err)
	}
	if cliCalls.Load() != 1 {
		t.Fatalf("expected 1 CLI fallback call on FetchQuotaFresh, got %d", cliCalls.Load())
	}
	d2 := ExtractModelQuotaDetails(s2, "gemini-4-neon")
	if d2 == nil || d2.Fraction5H != 0.95 || d2.FractionWeekly != 0.88 {
		t.Fatalf("expected fresh Gemini 0.95/0.88, got %+v", d2)
	}

	// 3. Age GeminiUpdatedAt beyond 3m (and UpdatedAt beyond 45s): FetchQuota refreshes via CLI fallback.
	entry, ok := getCachedQuotaEntryRaw("tammy-reuse-ttl", 0)
	if !ok {
		t.Fatalf("expected quota cache entry")
	}
	entry.UpdatedAt = time.Now().Add(-60 * time.Second)
	entry.GeminiUpdatedAt = time.Now().Add(-4 * time.Minute)
	rawAged, _ := json.Marshal(entry)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawAged, 0600); err != nil {
		t.Fatalf("write aged cache: %v", err)
	}

	if _, err := FetchQuota(context.Background(), "tammy-reuse-ttl"); err != nil {
		t.Fatalf("FetchQuota (after 3m) failed: %v", err)
	}
	if cliCalls.Load() != 2 {
		t.Fatalf("expected 2 CLI fallback calls after 3m reuse TTL expired, got %d", cliCalls.Load())
	}

	// 4. Expired reset window MUST bypass the 3m reuse TTL even when GeminiUpdatedAt is fresh.
	expiredSeed := CachedProfileQuota{
		UpdatedAt:       time.Now().Add(-60 * time.Second), // > 45s so fast-path misses
		GeminiUpdatedAt: time.Now().Add(-60 * time.Second), // < 3m reuse TTL
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.40, ResetTime: time.Now().Add(-1 * time.Minute)},
						{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.66, ResetTime: time.Now().Add(24 * time.Hour)},
					},
				},
			},
		},
	}
	rawExpired, _ := json.Marshal(expiredSeed)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawExpired, 0600); err != nil {
		t.Fatalf("write expired seed cache: %v", err)
	}
	if _, err := FetchQuota(context.Background(), "tammy-reuse-ttl"); err != nil {
		t.Fatalf("FetchQuota (expired reset) failed: %v", err)
	}
	if cliCalls.Load() != 3 {
		t.Fatalf("expected 3 CLI fallback calls when reset window expired within 3m, got %d", cliCalls.Load())
	}
}

func TestBuildAgyUsageEnv_IsolatesSubprocess(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "w5:pD")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/herdr.sock")
	t.Setenv(SwitchFileEnvVar, "/tmp/switch.json")

	env := buildAgyUsageEnv("tammy", "/tmp/prof-tammy", "/tmp/usage-home", "/tmp/real-home")
	got := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			got[k] = v
		}
	}

	for _, forbidden := range []string{"HERDR_PANE_ID", "HERDR_SOCKET_PATH", SwitchFileEnvVar} {
		if _, exists := got[forbidden]; exists {
			t.Errorf("expected %s stripped from agy usage env", forbidden)
		}
	}
	for k, want := range map[string]string{
		"HOME":                             "/tmp/usage-home",
		"AGYS_INTERNAL_EXEC":               "1",
		"AGYS_NO_KEEPALIVE":                "1",
		"AGYS_NO_PROFILE_SWITCH":           "1",
		"AGYS_NO_STATUSLINE":               "1",
		"AGYS_SKIP_KEYCHAIN":               "1",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
		"NO_COLOR":                         "1",
	} {
		if got[k] != want {
			t.Errorf("env %s = %q, want %q", k, got[k], want)
		}
	}
}
