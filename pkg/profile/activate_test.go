package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupActivateTestEnv(t *testing.T) (string, func()) {
	t.Helper()
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_NO_AUTO_ACTIVATE", "")
	t.Setenv("AGYS_AUTO_ACTIVATE", "")
	t.Setenv("AGYS_INTERNAL_EXEC", "")
	t.Setenv("CI", "")

	origFetch := activateFetchQuotaFn
	origFetchFresh := activateFetchQuotaFreshFn
	origRun := activateRunPromptFn
	origNow := activateNowFn
	origSpawn := activateSpawnFn

	cleanup := func() {
		activateFetchQuotaFn = origFetch
		activateFetchQuotaFreshFn = origFetchFresh
		activateRunPromptFn = origRun
		activateNowFn = origNow
		activateSpawnFn = origSpawn
	}
	return tempHome, cleanup
}

func createProfileWithMockToken(t *testing.T, name string) {
	t.Helper()
	dir, err := Create(name)
	if err != nil {
		t.Fatalf("Create(%q) failed: %v", name, err)
	}
	tokPath := filepath.Join(dir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokPath), 0700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	if err := os.WriteFile(tokPath, []byte(`{"token":{"access_token":"tok","expiry":"2030-01-01T00:00:00Z"}}`), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
}

func TestActivateUnactivatedProfiles(t *testing.T) {
	_, cleanup := setupActivateTestEnv(t)
	defer cleanup()

	createProfileWithMockToken(t, "unact")
	createProfileWithMockToken(t, "active")
	createProfileWithMockToken(t, "low5h")
	createProfileWithMockToken(t, "fg")
	createProfileWithMockToken(t, "errprof")
	if _, err := Create("notoken"); err != nil {
		t.Fatalf("Create(notoken) failed: %v", err)
	}

	now := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	activateNowFn = func() time.Time { return now }

	postActivated := false
	keepFullAfterRun := false
	quotas := func(name string) (*QuotaSummary, error) {
		switch name {
		case "unact":
			wk := 1.0
			if postActivated && !keepFullAfterRun {
				wk = 0.98
			}
			return geminiSummary(0.95, wk, now.Add(5*time.Hour), now.Add(7*24*time.Hour)), nil
		case "active":
			return geminiSummary(0.90, 0.75, now.Add(5*time.Hour), now.Add(5*24*time.Hour)), nil
		case "low5h":
			return geminiSummary(0.40, 1.0, now.Add(2*time.Hour), now.Add(7*24*time.Hour)), nil
		case "errprof":
			return nil, errors.New("quota boom")
		default:
			return geminiSummary(1.0, 1.0, now.Add(5*time.Hour), now.Add(7*24*time.Hour)), nil
		}
	}
	activateFetchQuotaFn = func(_ context.Context, name string) (*QuotaSummary, error) { return quotas(name) }
	activateFetchQuotaFreshFn = func(_ context.Context, name string) (*QuotaSummary, error) { return quotas(name) }

	var called []string
	activateRunPromptFn = func(_ context.Context, name, _ string) error {
		called = append(called, name)
		postActivated = true
		return nil
	}

	// Dry-run must not send prompts or record cooldown.
	dryRes, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Exclude: []string{"fg"},
		DryRun:  true,
		Fresh:   true,
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if len(called) != 0 {
		t.Fatalf("expected no prompt calls in dry-run, got %v", called)
	}

	byName := make(map[string]ProfileActivationResult, len(dryRes))
	for _, r := range dryRes {
		byName[r.ProfileName] = r
	}
	if byName["unact"].Status != ActivationStatusWouldActivate {
		t.Errorf("unact: want would_activate, got %+v", byName["unact"])
	}
	if byName["active"].Status != ActivationStatusAlreadyActive {
		t.Errorf("active: want already_active, got %+v", byName["active"])
	}
	if byName["low5h"].Status != ActivationStatusSkippedLow5H {
		t.Errorf("low5h: want skipped_low_5h, got %+v", byName["low5h"])
	}
	if byName["fg"].Status != ActivationStatusSkippedActiveSession {
		t.Errorf("fg: want skipped_active_session, got %+v", byName["fg"])
	}
	if byName["notoken"].Status != ActivationStatusSkippedNoToken {
		t.Errorf("notoken: want skipped_no_token, got %+v", byName["notoken"])
	}
	if byName["errprof"].Status != ActivationStatusFailed {
		t.Errorf("errprof: want failed, got %+v", byName["errprof"])
	}

	// Real activation runs only `unact`, updates cooldown, and refreshes post-activation weekly quota.
	res, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Exclude: []string{"fg"},
		Fresh:   true,
	})
	if err != nil {
		t.Fatalf("ActivateUnactivatedProfiles failed: %v", err)
	}
	if len(called) != 1 || called[0] != "unact" {
		t.Fatalf("expected only [unact] activated, got %v", called)
	}
	for _, r := range res {
		if r.ProfileName == "unact" {
			if r.Status != ActivationStatusActivated {
				t.Errorf("expected activated, got %+v", r)
			}
			if r.WeeklyAfter == nil || *r.WeeklyAfter != 0.98 {
				t.Errorf("expected weekly_after 0.98, got %+v", r.WeeklyAfter)
			}
		}
		if r.ProfileName == "active" && r.WeeklyAfter != nil {
			t.Errorf("expected nil weekly_after for already_active profile, got %+v", r.WeeklyAfter)
		}
	}
	// JSON output must omit unset five_h_after / weekly_after rather than emitting -1.
	jsonBytes, err := json.Marshal(byName["active"])
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if strings.Contains(string(jsonBytes), "weekly_after") || strings.Contains(string(jsonBytes), "five_h_after") {
		t.Errorf("expected post-activation fields omitted from JSON, got %s", jsonBytes)
	}

	// Even if server still reports 100%, cooldown blocks a duplicate ping until Force=true.
	postActivated = false
	called = nil
	resCooldown, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Profiles: []string{"unact"},
		Fresh:    true,
	})
	if err != nil {
		t.Fatalf("cooldown check failed: %v", err)
	}
	if len(resCooldown) != 1 || resCooldown[0].Status != ActivationStatusSkippedCooldown {
		t.Fatalf("expected skipped_cooldown, got %+v", resCooldown)
	}
	if len(called) != 0 {
		t.Fatalf("expected no prompt call during cooldown, got %v", called)
	}

	// Force=true bypasses cooldown; if server still reports 100% after prompt, message notes cooldown.
	keepFullAfterRun = true
	resForce, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Profiles: []string{"unact"},
		Force:    true,
		Fresh:    true,
	})
	if err != nil {
		t.Fatalf("force activation failed: %v", err)
	}
	if len(resForce) != 1 || resForce[0].Status != ActivationStatusActivated {
		t.Fatalf("expected activated with Force=true, got %+v", resForce)
	}
	if !strings.Contains(resForce[0].Message, "100%") {
		t.Errorf("expected note when server still reports 100%%, got %q", resForce[0].Message)
	}

	var buf bytes.Buffer
	RenderActivationTable(&buf, resForce)
	if !strings.Contains(buf.String(), "unact") || !strings.Contains(buf.String(), "activated") {
		t.Errorf("unexpected table output: %s", buf.String())
	}
}

func TestActivateUnactivatedProfiles_MissingAndDisabled(t *testing.T) {
	_, cleanup := setupActivateTestEnv(t)
	defer cleanup()

	createProfileWithMockToken(t, "disabledprof")
	if err := SetDisabled("disabledprof", true); err != nil {
		t.Fatalf("SetDisabled failed: %v", err)
	}

	if _, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Profiles: []string{"does-not-exist"},
	}); err == nil {
		t.Fatalf("expected error for missing explicit profile")
	}

	res, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Profiles: []string{"disabledprof"},
	})
	if err != nil {
		t.Fatalf("unexpected error for disabled profile: %v", err)
	}
	if len(res) != 1 || res[0].Status != ActivationStatusSkippedDisabled {
		t.Fatalf("expected skipped_disabled, got %+v", res)
	}
}

func TestBuildWeeklyActivationEnvAndArgs(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "pane-1")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/herdr.sock")
	t.Setenv(SwitchFileEnvVar, "/tmp/switch.json")

	env := buildWeeklyActivationEnv("work", "/tmp/work", "/tmp/home")
	has := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			has[k] = v
		}
	}
	for _, forbidden := range []string{"HERDR_PANE_ID", "HERDR_SOCKET_PATH", SwitchFileEnvVar} {
		if _, exists := has[forbidden]; exists {
			t.Errorf("expected %s stripped from activation env", forbidden)
		}
	}
	for k, want := range map[string]string{
		"AGYS_INTERNAL_EXEC":               "1",
		"AGYS_NO_AUTO_ACTIVATE":            "1",
		"AGYS_NO_KEEPALIVE":                "1",
		"AGYS_SKIP_KEYCHAIN":               "1",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
	} {
		if has[k] != want {
			t.Errorf("env %s: want %q, got %q", k, want, has[k])
		}
	}

	args := buildWeeklyActivationArgs("gemini-3.5-flash-lite")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--no-server", "--disable-slash-commands", "--mode plan", "--model gemini-3.5-flash-lite", "--print Reply OK"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in args %v", want, args)
		}
	}
}

func TestShouldAutoActivateAndArmWeeklyActivation(t *testing.T) {
	_, cleanup := setupActivateTestEnv(t)
	defer cleanup()

	if ShouldAutoActivate() {
		t.Errorf("expected ShouldAutoActivate=false by default (opt-in)")
	}
	t.Setenv(AutoActivateEnvVar, "1")
	if !ShouldAutoActivate() {
		t.Errorf("expected ShouldAutoActivate=true when AGYS_AUTO_ACTIVATE=1")
	}
	t.Setenv(NoAutoActivateEnvVar, "1")
	if ShouldAutoActivate() {
		t.Errorf("expected ShouldAutoActivate=false when AGYS_NO_AUTO_ACTIVATE=1")
	}
	t.Setenv(NoAutoActivateEnvVar, "")

	createProfileWithMockToken(t, "fg")
	spawnCalls := 0
	activateSpawnFn = func(exclude string) (int, error) {
		spawnCalls++
		return os.Getpid(), nil
	}

	// Only one profile (the excluded foreground profile) -> no spawn.
	ArmWeeklyActivation("fg")
	if spawnCalls != 0 {
		t.Fatalf("expected 0 spawns with no other eligible profile, got %d", spawnCalls)
	}

	// Add a second profile with token -> spawns once, then PID guard blocks duplicate spawn.
	createProfileWithMockToken(t, "idle")
	ArmWeeklyActivation("fg")
	if spawnCalls != 1 {
		t.Fatalf("expected 1 spawn, got %d", spawnCalls)
	}
	ArmWeeklyActivation("fg")
	if spawnCalls != 1 {
		t.Fatalf("expected PID guard to prevent duplicate spawn, got %d", spawnCalls)
	}
}

func TestResolveActivationModel_PrefersFlashLite(t *testing.T) {
	_, cleanup := setupActivateTestEnv(t)
	defer cleanup()

	err := SaveCachedDiscoveredModels(&DiscoveredModels{
		SchemaVersion: ModelCacheSchemaVersion,
		FetchedAt:     time.Now(),
		LatestFlash:   "gemini-3.8-flash",
		AllModels:     []string{"claude-opus-4-6-thinking", "gemini-4-hydrogen", "gemini-3.8-flash", "gemini-3.5-flash-lite", "gemini-3.8-flash-lite"},
	})
	if err != nil {
		t.Fatalf("SaveCachedDiscoveredModels failed: %v", err)
	}
	if got := ResolveActivationModel(); got != "gemini-3.8-flash-lite" {
		t.Errorf("expected gemini-3.8-flash-lite, got %q", got)
	}

	// If LatestFlash is absent from AllModels, prefer discovered Hydrogen/Pro over stale fallback.
	err = SaveCachedDiscoveredModels(&DiscoveredModels{
		SchemaVersion:  ModelCacheSchemaVersion,
		FetchedAt:      time.Now(),
		LatestFlash:    DefaultGeminiModel,
		LatestHydrogen: "gemini-4-hydrogen",
		AllModels:      []string{"claude-opus-4-6-thinking", "gemini-4-hydrogen"},
	})
	if err != nil {
		t.Fatalf("SaveCachedDiscoveredModels failed: %v", err)
	}
	if got := ResolveActivationModel(); got != "gemini-4-hydrogen" {
		t.Errorf("expected gemini-4-hydrogen, got %q", got)
	}

	// Non-Gemini AllModels[0] must never be selected even when no Gemini model is listed.
	err = SaveCachedDiscoveredModels(&DiscoveredModels{
		SchemaVersion: ModelCacheSchemaVersion,
		FetchedAt:     time.Now(),
		LatestFlash:   DefaultGeminiModel,
		AllModels:     []string{"claude-opus-4-6-thinking"},
	})
	if err != nil {
		t.Fatalf("SaveCachedDiscoveredModels failed: %v", err)
	}
	if got := ResolveActivationModel(); !IsGeminiModel(got) {
		t.Errorf("expected Gemini fallback model, got non-Gemini %q", got)
	}
}

func TestActivateUnactivatedProfiles_DedupeFailureAndBoundary(t *testing.T) {
	_, cleanup := setupActivateTestEnv(t)
	defer cleanup()

	createProfileWithMockToken(t, "dup")
	createProfileWithMockToken(t, "almost")

	now := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	activateNowFn = func() time.Time { return now }

	activateFetchQuotaFreshFn = func(_ context.Context, name string) (*QuotaSummary, error) {
		if name == "almost" {
			return geminiSummary(0.95, 0.999, now.Add(5*time.Hour), now.Add(7*24*time.Hour)), nil
		}
		return geminiSummary(0.95, 1.0, now.Add(5*time.Hour), now.Add(7*24*time.Hour)), nil
	}

	attempts := 0
	failNext := true
	activateRunPromptFn = func(_ context.Context, _ string, _ string) error {
		attempts++
		if failNext {
			return errors.New("temporary failure")
		}
		return nil
	}

	// Duplicate target with Force=true runs once, and failure must not record cooldown.
	resFail, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Profiles: []string{"dup", "dup", "almost"},
		Force:    true,
		Fresh:    true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resFail) != 2 {
		t.Fatalf("expected deduplicated 2 results, got %d (%+v)", len(resFail), resFail)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 prompt attempt for duplicated profile, got %d", attempts)
	}
	if resFail[0].Status != ActivationStatusFailed {
		t.Errorf("expected dup failed, got %+v", resFail[0])
	}
	if resFail[1].Status != ActivationStatusAlreadyActive {
		t.Errorf("expected almost (0.999) already_active, got %+v", resFail[1])
	}

	var buf bytes.Buffer
	RenderActivationTable(&buf, resFail)
	if !strings.Contains(buf.String(), "99.9%") {
		t.Errorf("expected 99.9%% in table output, got %s", buf.String())
	}

	// Because previous attempt failed, no cooldown was recorded and retry succeeds without Force.
	failNext = false
	// Place a directory at weekly_activation.json to verify save error surfaces as a warning.
	statePath, err := weeklyActivationStatePath()
	if err != nil {
		t.Fatalf("weeklyActivationStatePath failed: %v", err)
	}
	if err := os.MkdirAll(statePath, 0700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	resRetry, err := ActivateUnactivatedProfiles(context.Background(), ActivateOptions{
		Profiles: []string{"dup"},
		Fresh:    true,
	})
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if attempts != 2 || resRetry[0].Status != ActivationStatusActivated {
		t.Fatalf("expected retry to succeed (attempts=%d), got %+v", attempts, resRetry)
	}
	if !strings.Contains(resRetry[0].Message, "warning: failed to save cooldown") {
		t.Errorf("expected cooldown save warning, got %q", resRetry[0].Message)
	}
}

func TestParseActivationJSONErrorAndGuards(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain text ok", "OK", ""},
		{"json ok", `{"result":"OK","is_error":false}`, ""},
		{"json null error", `{"error":null,"result":"OK"}`, ""},
		{"json string error", `{"error":"invalid model"}`, "invalid model"},
		{"json object error", `{"error":{"message":"quota exhausted"}}`, "quota exhausted"},
		{"json is_error true", `{"is_error":true,"result":"boom"}`, "boom"},
		{"json is_error bare", `{"is_error":true}`, "agy reported is_error=true"},
	}
	for _, tc := range cases {
		if got := parseActivationJSONError([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	_, cleanup := setupActivateTestEnv(t)
	defer cleanup()
	t.Setenv(AutoActivateEnvVar, "1")
	t.Setenv("AGYS_INTERNAL_EXEC", "1")
	if ShouldAutoActivate() {
		t.Errorf("expected ShouldAutoActivate=false when AGYS_INTERNAL_EXEC=1")
	}
	t.Setenv("AGYS_INTERNAL_EXEC", "")
	t.Setenv("CI", "true")
	if ShouldAutoActivate() {
		t.Errorf("expected ShouldAutoActivate=false when CI is set")
	}
	if got := ActivationTimeoutForCount(6); got <= 3*time.Minute {
		t.Errorf("expected scaled timeout > 3m for 6 profiles, got %v", got)
	}
}
