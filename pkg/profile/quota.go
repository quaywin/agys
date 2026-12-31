package profile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

var httpClient = &http.Client{
	Timeout: 10 * time.Second,
}

const (
	projectIDFilename            = "project_id"
	noProjectCacheFilename       = "no_project_cache.json"
	emailFilename                = "email"
	tierCacheFilename            = "tier_cache.json"
	quotaCacheFilename           = "quota_cache.json"
	minAntigravityQuotaClientVer = "2.35.0"
	cliUsageReuseTTL             = 3 * time.Minute
	// TierCacheTTL defines how long cached profile subscription tier metadata stays fresh.
	TierCacheTTL = 6 * time.Hour
)

const (
	defaultLoadCodeAssistURL           = "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
	defaultRetrieveUserQuotaSummaryURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	defaultFetchLicensesURL            = "https://aicode.googleapis.com/v1alpha:fetchLicenses"
	defaultOAuthTokenURL               = "https://oauth2.googleapis.com/token"
)

var (
	loadCodeAssistURL           = defaultLoadCodeAssistURL
	retrieveUserQuotaSummaryURL = defaultRetrieveUserQuotaSummaryURL
	fetchLicensesURL            = defaultFetchLicensesURL
	oauthTokenURL               = defaultOAuthTokenURL
)

var (
	antigravityUAOnce sync.Once
	antigravityUA     string
)

// compareSimpleVersions compares dotted numeric version strings (e.g. "2.35.0" vs "2.34.0").
// Returns 1 if a > b, -1 if a < b, 0 if equal.
func compareSimpleVersions(a, b string) int {
	pa := strings.Split(strings.TrimPrefix(strings.TrimSpace(a), "v"), ".")
	pb := strings.Split(strings.TrimPrefix(strings.TrimSpace(b), "v"), ".")
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(strings.SplitN(pa[i], "-", 2)[0])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(strings.SplitN(pb[i], "-", 2)[0])
		}
		if va > vb {
			return 1
		}
		if va < vb {
			return -1
		}
	}
	return 0
}

// getAntigravityUserAgent returns an Antigravity client User-Agent >= 2.35.0 so that
// Cloud Code's retrieveUserQuotaSummary returns all quota groups including Gemini Models.
func getAntigravityUserAgent() string {
	antigravityUAOnce.Do(func() {
		ver := minAntigravityQuotaClientVer
		if runtime.GOOS == "darwin" {
			for _, plist := range []string{
				"/Applications/Antigravity.app/Contents/Info.plist",
				"/Applications/Antigravity IDE.app/Contents/Info.plist",
			} {
				if _, err := os.Stat(plist); err == nil {
					if out, err := exec.Command("defaults", "read", plist, "CFBundleShortVersionString").Output(); err == nil {
						installed := strings.TrimSpace(string(out))
						if installed != "" && compareSimpleVersions(installed, ver) > 0 {
							ver = installed
						}
					}
				}
			}
		}
		antigravityUA = fmt.Sprintf("antigravity/%s %s/%s", ver, runtime.GOOS, runtime.GOARCH)
	})
	return antigravityUA
}

// classifyQuotaKeyWindow classifies an identifier/label/window string into 5h or weekly quota window.
func classifyQuotaKeyWindow(fields ...string) (is5H bool, isWeekly bool) {
	for _, f := range fields {
		s := strings.ToLower(strings.TrimSpace(f))
		if s == "" {
			continue
		}
		if strings.Contains(s, "week") || strings.Contains(s, "7d") {
			isWeekly = true
		}
		if strings.Contains(s, "5h") || strings.Contains(s, "5-hour") || strings.Contains(s, "5_hour") ||
			strings.Contains(s, "five_hour") || strings.Contains(s, "five-hour") || strings.Contains(s, "five hour") {
			is5H = true
		}
	}
	if isWeekly {
		is5H = false
	}
	return is5H, isWeekly
}

// classifyQuotaGroup determines whether a QuotaGroup tracks 3P (Claude/GPT) or Gemini quota.
func classifyQuotaGroup(group *QuotaGroup) (isGroup3P bool, isGroupGemini bool) {
	if group == nil {
		return false, false
	}
	gName := strings.ToLower(strings.TrimSpace(group.DisplayName))
	gDesc := strings.ToLower(strings.TrimSpace(group.Description))
	isGroup3P = Is3PModel(gName) || Is3PModel(gDesc) || strings.Contains(gName, "3p") || strings.Contains(gDesc, "3p")
	isGroupGemini = !isGroup3P && (IsGeminiModel(gName) || IsGeminiModel(gDesc))
	return isGroup3P, isGroupGemini
}

// CachedProfileQuota stores cached user quota summary with timestamps.
type CachedProfileQuota struct {
	Summary         *QuotaSummary `json:"summary"`
	UpdatedAt       time.Time     `json:"updated_at"`
	GeminiUpdatedAt time.Time     `json:"gemini_updated_at,omitempty"`
}

func saveCachedQuotaWithGeminiTime(profileName string, summary *QuotaSummary, geminiUpdatedAt time.Time) error {
	if profileName == "" || summary == nil {
		return nil
	}
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return err
	}
	cached := CachedProfileQuota{
		Summary:         summary,
		UpdatedAt:       time.Now(),
		GeminiUpdatedAt: geminiUpdatedAt,
	}
	data, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(profileDir, quotaCacheFilename), data, 0600)
}

// SaveCachedQuota saves the quota summary for a profile to local disk cache.
func SaveCachedQuota(profileName string, summary *QuotaSummary) error {
	var geminiUpdatedAt time.Time
	if hasGeminiQuotaGroup(summary) {
		geminiUpdatedAt = time.Now()
	}
	return saveCachedQuotaWithGeminiTime(profileName, summary, geminiUpdatedAt)
}

// UpdateCachedQuotaFractions updates the cached quota summary with newly parsed real-time fractions.
func UpdateCachedQuotaFractions(profileName, modelName string, details *ModelQuotaDetails) error {
	if profileName == "" || details == nil {
		return nil
	}
	summary, ok := getCachedQuotaRaw(profileName, 0)
	if !ok || summary == nil {
		summary = &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-5h", Window: "5h"},
						{BucketID: "gemini-weekly", Window: "weekly"},
					},
				},
				{
					DisplayName: "Claude and GPT models",
					Buckets: []QuotaBucket{
						{BucketID: "3p-5h", Window: "5h"},
						{BucketID: "3p-weekly", Window: "weekly"},
					},
				},
			},
		}
	}

	is3P := Is3PModel(modelName)
	targetIdx := -1
	for i := range summary.Groups {
		isGroup3P, _ := classifyQuotaGroup(&summary.Groups[i])
		if is3P == isGroup3P {
			targetIdx = i
			if details.GroupName != "" && strings.EqualFold(summary.Groups[i].DisplayName, details.GroupName) {
				break
			}
		}
	}

	if targetIdx == -1 {
		dispName := "Gemini Models"
		if is3P {
			dispName = "Claude and GPT models"
		}
		summary.Groups = append(summary.Groups, QuotaGroup{
			DisplayName: dispName,
		})
		targetIdx = len(summary.Groups) - 1
	}

	group := &summary.Groups[targetIdx]
	updated5H, updatedWeekly := false, false
	for j := range group.Buckets {
		b := &group.Buckets[j]
		is5H, isWeekly := classifyQuotaKeyWindow(b.Window, b.DisplayName, b.BucketID)
		if is5H && details.Fraction5H >= 0 {
			b.RemainingFraction = details.Fraction5H
			if !details.ResetTime5H.IsZero() {
				b.ResetTime = details.ResetTime5H
			}
			updated5H = true
		}
		if isWeekly && details.FractionWeekly >= 0 {
			b.RemainingFraction = details.FractionWeekly
			if !details.ResetTimeWeekly.IsZero() {
				b.ResetTime = details.ResetTimeWeekly
			}
			updatedWeekly = true
		}
	}
	if !updated5H && details.Fraction5H >= 0 {
		prefix := "gemini"
		if is3P {
			prefix = "3p"
		}
		group.Buckets = append(group.Buckets, QuotaBucket{
			BucketID:          prefix + "-5h",
			Window:            "5h",
			RemainingFraction: details.Fraction5H,
			ResetTime:         details.ResetTime5H,
		})
	}
	if !updatedWeekly && details.FractionWeekly >= 0 {
		prefix := "gemini"
		if is3P {
			prefix = "3p"
		}
		group.Buckets = append(group.Buckets, QuotaBucket{
			BucketID:          prefix + "-weekly",
			Window:            "weekly",
			RemainingFraction: details.FractionWeekly,
			ResetTime:         details.ResetTimeWeekly,
		})
	}

	return SaveCachedQuota(profileName, summary)
}

// GetCachedQuota returns the cached quota summary if available (with expired reset windows
// normalized to 100%). If maxAge > 0 and the cache is older than maxAge, it returns (nil, false).
func GetCachedQuota(profileName string, maxAge time.Duration) (*QuotaSummary, bool) {
	summary, ok := getCachedQuotaRaw(profileName, maxAge)
	if !ok {
		return nil, false
	}
	NormalizeQuotaSummary(summary)
	return summary, true
}

// NormalizeQuotaSummary rewrites every bucket's remaining fraction through
// EffectiveRemainingFraction (expired windows read as 100%).
func NormalizeQuotaSummary(summary *QuotaSummary) {
	if summary == nil {
		return
	}
	for i := range summary.Groups {
		for j := range summary.Groups[i].Buckets {
			b := &summary.Groups[i].Buckets[j]
			b.RemainingFraction = EffectiveRemainingFraction(b.RemainingFraction, b.ResetTime)
		}
	}
}

func getCachedQuotaEntryRaw(profileName string, maxAge time.Duration) (*CachedProfileQuota, bool) {
	if profileName == "" {
		return nil, false
	}
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(profileDir, quotaCacheFilename))
	if err != nil {
		return nil, false
	}
	var cached CachedProfileQuota
	if err := json.Unmarshal(data, &cached); err != nil || cached.Summary == nil {
		return nil, false
	}
	if maxAge > 0 && time.Since(cached.UpdatedAt) > maxAge {
		return nil, false
	}
	return &cached, true
}

// getCachedQuotaRaw returns the cached summary exactly as stored — used by
// write paths that must not persist derived (normalized) values.
func getCachedQuotaRaw(profileName string, maxAge time.Duration) (*QuotaSummary, bool) {
	entry, ok := getCachedQuotaEntryRaw(profileName, maxAge)
	if !ok || entry == nil {
		return nil, false
	}
	return entry.Summary, true
}

func calculateTokenFingerprint(token *OAuthToken) string {
	if token == nil || token.Token.AccessToken == "" {
		return ""
	}
	h := sha256.Sum256([]byte(token.Token.RefreshToken + ":" + token.Token.AccessToken))
	return fmt.Sprintf("%x", h[:16])
}

// GetCachedEmail reads the cached Google account email for a given profile, verifying it matches the current token.
func GetCachedEmail(profileName string) (string, error) {
	token, err := ReadToken(profileName)
	if err != nil {
		// Token doesn't exist or is unreadable -> invalidate cached email if present
		if profileDir, dirErr := GetProfileDir(profileName); dirErr == nil {
			_ = os.Remove(filepath.Join(profileDir, emailFilename))
		}
		return "", err
	}

	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return "", err
	}

	cachePath := filepath.Join(profileDir, emailFilename)
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return "", err
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 0 {
		return "", fmt.Errorf("empty email cache file")
	}

	email := strings.TrimSpace(lines[0])
	if email == "" {
		return "", fmt.Errorf("empty email in cache file")
	}

	currentFP := calculateTokenFingerprint(token)
	if len(lines) < 2 {
		// Legacy single-line email cache file (no fingerprint) -> force re-verification
		return "", fmt.Errorf("legacy email cache file without token fingerprint")
	}

	cachedFP := strings.TrimSpace(lines[1])
	if currentFP == "" || cachedFP != currentFP {
		// Fingerprint mismatch -> token changed or cache stale
		return "", fmt.Errorf("token fingerprint mismatch (cached: %s, current: %s)", cachedFP, currentFP)
	}

	return email, nil
}

// SaveCachedEmail saves the cached Google account email for a given profile with token fingerprint.
func SaveCachedEmail(profileName string, email string) error {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return err
	}

	token, _ := ReadToken(profileName)
	fp := calculateTokenFingerprint(token)

	cachePath := filepath.Join(profileDir, emailFilename)
	content := strings.TrimSpace(email) + "\n" + fp + "\n"
	return WriteFileAtomic(cachePath, []byte(content), 0600)
}

// FetchProfileEmail retrieves the Google account email for a profile via userinfo endpoint.
func FetchProfileEmail(ctx context.Context, profileName string) (string, error) {
	cached, err := GetCachedEmail(profileName)
	if err == nil && cached != "" {
		return cached, nil
	}

	token, err := ReadToken(profileName)
	if err != nil {
		return "", err
	}
	if email := strings.TrimSpace(token.IDTokenEmail); email != "" {
		_ = SaveCachedEmail(profileName, email)
		return email, nil
	}
	if IsTokenExpired(token) {
		if refreshErr := RefreshToken(ctx, profileName); refreshErr == nil {
			if refreshedToken, readErr := ReadToken(profileName); readErr == nil && refreshedToken.Token.AccessToken != "" {
				token = refreshedToken
			}
		}
	}
	if token.Token.AccessToken == "" {
		return "", fmt.Errorf("access token is empty")
	}

	req, err := http.NewRequestWithContext(ctx, "GET", "https://www.googleapis.com/oauth2/v3/userinfo", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token.Token.AccessToken)
	req.Header.Set("User-Agent", getAntigravityUserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", formatHTTPError(resp.StatusCode, body)
	}

	var uinfo struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&uinfo); err != nil {
		return "", err
	}

	if uinfo.Email != "" {
		_ = SaveCachedEmail(profileName, uinfo.Email)
	}

	return uinfo.Email, nil
}

var (
	cidBytes        = []byte{107, 106, 109, 107, 106, 106, 108, 106, 108, 106, 111, 99, 107, 119, 46, 55, 50, 41, 41, 51, 52, 104, 50, 104, 107, 54, 57, 40, 63, 104, 105, 111, 44, 46, 53, 54, 53, 48, 50, 110, 61, 110, 106, 105, 63, 42, 116, 59, 42, 42, 41, 116, 61, 53, 53, 61, 54, 63, 47, 41, 63, 40, 57, 53, 52, 46, 63, 52, 46, 116, 57, 53, 55}
	secBytes        = []byte{29, 21, 25, 9, 10, 2, 119, 17, 111, 98, 28, 13, 8, 110, 98, 108, 22, 62, 22, 16, 107, 55, 22, 24, 98, 41, 2, 25, 110, 32, 108, 43, 30, 27, 60}
	unifiedCidBytes = []byte{98, 98, 110, 105, 111, 110, 99, 107, 99, 106, 111, 104, 119, 105, 108, 46, 40, 57, 107, 48, 48, 56, 105, 46, 61, 47, 51, 59, 57, 105, 104, 53, 44, 108, 57, 53, 62, 104, 108, 98, 57, 111, 56, 54, 50, 116, 59, 42, 42, 41, 116, 61, 53, 53, 61, 54, 63, 47, 41, 63, 40, 57, 53, 52, 46, 63, 52, 46, 116, 57, 53, 55}
	unifiedSecBytes = []byte{29, 21, 25, 9, 10, 2, 119, 99, 3, 11, 13, 42, 28, 109, 8, 13, 30, 25, 106, 11, 14, 62, 48, 119, 3, 34, 17, 23, 45, 8, 106, 0, 46, 41, 2}
)

func decodeXORBytes(encoded []byte) string {
	out := make([]byte, len(encoded))
	for i, b := range encoded {
		out[i] = b ^ 0x5A
	}
	return string(out)
}

func getOAuthCredentials() (string, string) {
	return decodeXORBytes(cidBytes), decodeXORBytes(secBytes)
}

func getUnifiedOAuthCredentials() (string, string) {
	return decodeXORBytes(unifiedCidBytes), decodeXORBytes(unifiedSecBytes)
}

// ErrUnauthenticated indicates that the session has expired or credentials are invalid.
var ErrUnauthenticated = errors.New("session expired or invalid credentials (re-login required: agys switch <profile>)")

var errEmptyProjectID = errors.New("cloudaicompanionProject is empty in response")

type noProjectCacheEntry struct {
	TierOmitted bool      `json:"tierOmitted,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// OAuthToken represents the structure of antigravity-oauth-token or antigravity-oauth-token-unified file.
type OAuthToken struct {
	Token struct {
		AccessToken  string    `json:"access_token"`
		TokenType    string    `json:"token_type"`
		RefreshToken string    `json:"refresh_token"`
		Expiry       time.Time `json:"expiry"`
	} `json:"token"`
	AuthMethod   string `json:"auth_method,omitempty"`
	Unified      bool   `json:"unified,omitempty"`
	IDTokenEmail string `json:"id_token_email,omitempty"`
}

// QuotaBucket represents a single quota limit (5-hour or weekly).
type QuotaBucket struct {
	BucketID          string    `json:"bucketId"`
	DisplayName       string    `json:"displayName"`
	Window            string    `json:"window"`
	ResetTime         time.Time `json:"resetTime"`
	Description       string    `json:"description"`
	RemainingFraction float64   `json:"remainingFraction"`
}

// QuotaGroup represents a group of models sharing the same quota limits.
type QuotaGroup struct {
	DisplayName string        `json:"displayName"`
	Description string        `json:"description"`
	Buckets     []QuotaBucket `json:"buckets"`
}

// QuotaSummary represents the response from retrieveUserQuotaSummary endpoint.
type QuotaSummary struct {
	Groups      []QuotaGroup `json:"groups"`
	Description string       `json:"description"`
}

// CodeAssistTier represents a subscription/quota tier returned by loadCodeAssist.
type CodeAssistTier struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ProfileTierInfo stores cached subscription/plan tier metadata for a profile.
type ProfileTierInfo struct {
	TierID          string    `json:"tierId,omitempty"`
	TierName        string    `json:"tierName,omitempty"`
	Label           string    `json:"label,omitempty"`
	CurrentTierID   string    `json:"currentTierId,omitempty"`
	CurrentTierName string    `json:"currentTierName,omitempty"`
	Fingerprint     string    `json:"fingerprint,omitempty"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// ProfileQuotaInfo represents the collected quota data for a specific profile.
type ProfileQuotaInfo struct {
	ProfileName   string        `json:"profileName"`
	Email         string        `json:"email,omitempty"`
	Tier          string        `json:"tier,omitempty"`
	Active        bool          `json:"active"`
	Error         string        `json:"error,omitempty"`
	Quota         *QuotaSummary `json:"quota,omitempty"`
	CLIConfigured bool          `json:"cliConfigured"`
	IDEConfigured bool          `json:"ideConfigured"`
	Configured    string        `json:"configured,omitempty"`
}

// ReadToken reads the oauth token for a given profile.
func ReadToken(profileName string) (*OAuthToken, error) {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, err
	}
	return ReadTokenFromDir(profileDir)
}

// IsTokenExpired checks if the token is expired or will expire in less than 2 minutes.
func IsTokenExpired(token *OAuthToken) bool {
	if token.Token.AccessToken == "" {
		return true
	}
	return time.Now().Add(2 * time.Minute).After(token.Token.Expiry)
}

type oauthRefreshResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
}

func isUnauthorizedClientError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unauthorized_client")
}

func exchangeRefreshToken(ctx context.Context, clientID, clientSecret, refreshToken string) (*oauthRefreshResponse, error) {
	data := url.Values{}
	data.Set("client_id", clientID)
	data.Set("client_secret", clientSecret)
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)

	req, err := http.NewRequestWithContext(ctx, "POST", oauthTokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OAuth token refresh request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(body), "invalid_grant") {
			return nil, fmt.Errorf("%w (%s)", ErrUnauthenticated, string(body))
		}
		return nil, fmt.Errorf("OAuth token refresh failed (status %d): %s", resp.StatusCode, string(body))
	}

	var res oauthRefreshResponse
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("failed to parse OAuth token response: %w", err)
	}
	if res.AccessToken == "" {
		return nil, fmt.Errorf("received empty access_token from OAuth endpoint")
	}
	return &res, nil
}

// refreshOAuthTokenDirect refreshes the OAuth access token using Google's OAuth endpoint and saves the new token to disk.
func refreshOAuthTokenDirect(ctx context.Context, profileName string) error {
	token, err := ReadToken(profileName)
	if err != nil {
		return err
	}

	refreshToken := token.Token.RefreshToken
	if refreshToken == "" {
		return fmt.Errorf("refresh_token is empty")
	}

	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return err
	}

	isUnified := token.Unified || hasUnifiedTokenFile(profileDir)
	primaryCID, primarySec := getOAuthCredentials()
	fallbackCID, fallbackSec := getUnifiedOAuthCredentials()
	if isUnified {
		primaryCID, primarySec, fallbackCID, fallbackSec = fallbackCID, fallbackSec, primaryCID, primarySec
	}

	res, err := exchangeRefreshToken(ctx, primaryCID, primarySec, refreshToken)
	if err != nil && isUnauthorizedClientError(err) {
		if fbRes, fbErr := exchangeRefreshToken(ctx, fallbackCID, fallbackSec, refreshToken); fbErr == nil {
			res, err = fbRes, nil
		}
	}
	if err != nil {
		return err
	}

	// Update token fields
	token.Token.AccessToken = res.AccessToken
	if res.ExpiresIn > 0 {
		token.Token.Expiry = time.Now().Add(time.Duration(res.ExpiresIn) * time.Second)
	} else {
		token.Token.Expiry = time.Now().Add(1 * time.Hour)
	}
	if res.RefreshToken != "" {
		token.Token.RefreshToken = res.RefreshToken
	}
	if res.TokenType != "" {
		token.Token.TokenType = res.TokenType
	}

	updatedData, err := json.MarshalIndent(token, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal updated token: %w", err)
	}

	return WriteTokenToProfile(profileDir, string(updatedData))
}

// RefreshToken refreshes the OAuth access token for a given profile using Google's OAuth endpoint.
func RefreshToken(ctx context.Context, profileName string) error {
	return refreshOAuthTokenDirect(ctx, profileName)
}

func calculateTierFingerprint(token *OAuthToken) string {
	if token == nil || (token.Token.RefreshToken == "" && token.Token.AccessToken == "") {
		return ""
	}
	// Key tier cache by refresh token when available so periodic access-token
	// refreshes do not prematurely invalidate the 6h tier cache, while still
	// invalidating immediately when the user re-authenticates or switches accounts.
	key := token.Token.RefreshToken
	if key == "" {
		key = token.Token.AccessToken
	}
	h := sha256.Sum256([]byte("tier:" + key))
	return fmt.Sprintf("%x", h[:16])
}

// NormalizeTierLabel maps loadCodeAssist paidTier/currentTier metadata into a concise plan label
// such as "Free", "Pro", "Pro Trial", "Ultra", or "Ultra Trial".
func NormalizeTierLabel(paidTier, currentTier *CodeAssistTier) string {
	classify := func(t *CodeAssistTier) string {
		if t == nil {
			return ""
		}
		idL := strings.ToLower(strings.TrimSpace(t.ID))
		nameL := strings.ToLower(strings.TrimSpace(t.Name))
		combined := idL + " " + nameL
		isTrial := strings.Contains(idL, "trial") || strings.Contains(nameL, "trial")

		switch {
		case strings.Contains(combined, "ultra"):
			if isTrial {
				return "Ultra Trial"
			}
			return "Ultra"
		case strings.Contains(idL, "pro") || strings.Contains(nameL, "pro"):
			if isTrial {
				return "Pro Trial"
			}
			return "Pro"
		case strings.Contains(combined, "enterprise"):
			return "Enterprise"
		case strings.Contains(idL, "free") || strings.Contains(nameL, "starter") || strings.Contains(nameL, "free"):
			return "Free"
		case idL == "standard-tier":
			return "Standard"
		}
		if name := strings.TrimSpace(t.Name); name != "" && !strings.EqualFold(name, "Antigravity") {
			return name
		}
		return strings.TrimSpace(t.ID)
	}

	if label := classify(paidTier); label != "" {
		return label
	}
	return classify(currentTier)
}

// GetCachedTier reads the cached subscription tier label for profileName, validating token fingerprint and maxAge.
func GetCachedTier(profileName string, maxAge time.Duration) (string, bool) {
	token, err := ReadToken(profileName)
	if err != nil {
		if profileDir, dirErr := GetProfileDir(profileName); dirErr == nil {
			_ = os.Remove(filepath.Join(profileDir, tierCacheFilename))
		}
		return "", false
	}

	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return "", false
	}

	data, err := os.ReadFile(filepath.Join(profileDir, tierCacheFilename))
	if err != nil {
		return "", false
	}

	var info ProfileTierInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return "", false
	}

	currentFP := calculateTierFingerprint(token)
	if currentFP == "" || info.Fingerprint != currentFP {
		return "", false
	}
	if maxAge > 0 && time.Since(info.UpdatedAt) > maxAge {
		return "", false
	}
	return info.Label, true
}

// SaveCachedTier persists tier metadata for profileName bound to its current token fingerprint.
func SaveCachedTier(profileName string, info *ProfileTierInfo) error {
	if profileName == "" || info == nil {
		return nil
	}
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return err
	}
	token, _ := ReadToken(profileName)
	toSave := *info
	toSave.Fingerprint = calculateTierFingerprint(token)
	if toSave.UpdatedAt.IsZero() {
		toSave.UpdatedAt = time.Now()
	}
	data, err := json.Marshal(toSave)
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(profileDir, tierCacheFilename), data, 0600)
}

// FetchProfileTier returns the profile's plan/tier label ("Free", "Pro", "Pro Trial", "Ultra", etc.),
// using cached tier metadata when fresh (< 6h) or querying loadCodeAssist otherwise.
func FetchProfileTier(ctx context.Context, profileName string) (string, error) {
	if cached, ok := GetCachedTier(profileName, TierCacheTTL); ok {
		return cached, nil
	}

	token, err := ReadToken(profileName)
	if err != nil {
		return "", err
	}
	if IsTokenExpired(token) {
		if refreshErr := RefreshToken(ctx, profileName); refreshErr == nil {
			if refreshedToken, readErr := ReadToken(profileName); readErr == nil && refreshedToken.Token.AccessToken != "" {
				token = refreshedToken
			}
		}
	}
	if token.Token.AccessToken == "" {
		return "", fmt.Errorf("access token is empty")
	}

	projectID, tierInfo, loadErr := resolveCodeAssistAndTier(ctx, profileName, token.Token.AccessToken, true, false)
	if loadErr != nil && (isUnauthenticatedError(loadErr) || IsTokenExpired(token)) {
		if refreshErr := RefreshToken(ctx, profileName); refreshErr == nil {
			if refreshedToken, readErr := ReadToken(profileName); readErr == nil && refreshedToken.Token.AccessToken != "" {
				projectID, tierInfo, loadErr = resolveCodeAssistAndTier(ctx, profileName, refreshedToken.Token.AccessToken, true, false)
			}
		}
	}

	_ = projectID
	if tierInfo != nil {
		return tierInfo.Label, nil
	}
	if stale, ok := GetCachedTier(profileName, 0); ok {
		return stale, nil
	}
	return "", loadErr
}

// GetCachedProjectID reads the cached project ID for a given profile, if it exists.
func GetCachedProjectID(profileName string) (string, error) {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return "", err
	}
	cachePath := filepath.Join(profileDir, projectIDFilename)
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// SaveCachedProjectID saves the project ID for a given profile.
func SaveCachedProjectID(profileName string, projectID string) error {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(projectID)
	if trimmed != "" {
		_ = os.Remove(filepath.Join(profileDir, noProjectCacheFilename))
	}
	cachePath := filepath.Join(profileDir, projectIDFilename)
	return os.WriteFile(cachePath, []byte(trimmed+"\n"), 0600)
}

func getNoProjectCache(profileName string, maxAge time.Duration) (*noProjectCacheEntry, bool) {
	token, err := ReadToken(profileName)
	if err != nil {
		if profileDir, dirErr := GetProfileDir(profileName); dirErr == nil {
			_ = os.Remove(filepath.Join(profileDir, noProjectCacheFilename))
		}
		return nil, false
	}
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(profileDir, noProjectCacheFilename))
	if err != nil {
		return nil, false
	}
	var entry noProjectCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, false
	}
	currentFP := calculateTierFingerprint(token)
	if currentFP == "" || entry.Fingerprint != currentFP {
		return nil, false
	}
	if maxAge > 0 && time.Since(entry.UpdatedAt) > maxAge {
		return nil, false
	}
	return &entry, true
}

func saveNoProjectCache(profileName string, tierOmitted bool) {
	if profileName == "" {
		return
	}
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return
	}
	token, _ := ReadToken(profileName)
	fp := calculateTierFingerprint(token)
	if fp == "" {
		return
	}
	entry := noProjectCacheEntry{
		TierOmitted: tierOmitted,
		Fingerprint: fp,
		UpdatedAt:   time.Now(),
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = WriteFileAtomic(filepath.Join(profileDir, noProjectCacheFilename), data, 0600)
}

// isUnauthenticatedError checks if an error indicates a 401 or unauthenticated response.
func isUnauthenticatedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnauthenticated) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "401") || strings.Contains(strings.ToUpper(msg), "UNAUTHENTICATED")
}

// formatHTTPError formats HTTP response errors cleanly.
func formatHTTPError(statusCode int, body []byte) error {
	if statusCode == http.StatusUnauthorized {
		var errResp struct {
			Error struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
		}
		if jsonErr := json.Unmarshal(body, &errResp); jsonErr == nil && errResp.Error.Status != "" {
			return fmt.Errorf("HTTP status 401 (%s): %w", errResp.Error.Status, ErrUnauthenticated)
		}
		return fmt.Errorf("HTTP status 401: %w", ErrUnauthenticated)
	}
	return fmt.Errorf("HTTP status %d: %s", statusCode, string(body))
}

// FetchQuota retrieves the quota summary for a specific profile.
// It returns fresh cached quota (< 45 seconds old) immediately, or fetches from API and caches the result.
func FetchQuota(ctx context.Context, profileName string) (*QuotaSummary, error) {
	return fetchQuota(ctx, profileName, false)
}

// FetchQuotaFresh bypasses the short-TTL (45s) disk cache to retrieve up-to-date quota
// directly from the upstream API / CLI telemetry, falling back to stale cache only if fetch fails.
func FetchQuotaFresh(ctx context.Context, profileName string) (*QuotaSummary, error) {
	return fetchQuota(ctx, profileName, true)
}

func fetchQuota(ctx context.Context, profileName string, bypassFreshCache bool) (*QuotaSummary, error) {
	// 0. Fast-path: Check fresh cache (TTL 45s) for instant 0ms latency,
	// unless bypassed or a cached bucket's reset boundary has already passed.
	if !bypassFreshCache {
		if cached, fresh := getCachedQuotaRaw(profileName, 45*time.Second); fresh && cached != nil && !hasExpiredResetWindow(cached) {
			if hasGeminiQuotaGroup(cached) {
				NormalizeQuotaSummary(cached)
				return cached, nil
			}
			if cliSummary, cliErr := callCLIUsageFallback(ctx, profileName); cliErr == nil && cliSummary != nil {
				merged := mergeQuotaSummaries(cached, cliSummary)
				_ = SaveCachedQuota(profileName, merged)
				NormalizeQuotaSummary(merged)
				return merged, nil
			}
			NormalizeQuotaSummary(cached)
			return cached, nil
		}
	}

	// 1. Read token
	token, err := ReadToken(profileName)
	if err != nil {
		// If read token failed, fallback to stale cached quota if available (< 4 hours)
		if stale, ok := GetCachedQuota(profileName, 4*time.Hour); ok && stale != nil {
			return stale, nil
		}
		return nil, err
	}

	// Pre-flight check: If token is already marked expired, attempt refresh first
	if IsTokenExpired(token) {
		if refreshErr := RefreshToken(ctx, profileName); refreshErr == nil {
			if refreshedToken, readErr := ReadToken(profileName); readErr == nil && refreshedToken.Token.AccessToken != "" {
				token = refreshedToken
			}
		}
	}

	accessToken := token.Token.AccessToken
	if accessToken == "" {
		if stale, ok := GetCachedQuota(profileName, 4*time.Hour); ok && stale != nil {
			return stale, nil
		}
		return nil, fmt.Errorf("access token is empty (not logged in)")
	}

	// 2. First attempt: try using existing access_token directly
	_, hasCachedTier := GetCachedTier(profileName, TierCacheTTL)
	projectID, err := GetCachedProjectID(profileName)
	if err != nil || projectID == "" {
		projectID, _, err = resolveCodeAssistAndTier(ctx, profileName, accessToken, !hasCachedTier, true)
	}

	var summary *QuotaSummary
	if err == nil && projectID != "" {
		summary, err = retrieveUserQuotaSummary(ctx, accessToken, projectID)
	}

	// 3. If direct fetch failed with unauthenticated error or token expired, attempt refresh once
	if err != nil && (isUnauthenticatedError(err) || IsTokenExpired(token)) {
		if refreshErr := RefreshToken(ctx, profileName); refreshErr == nil {
			if refreshedToken, readErr := ReadToken(profileName); readErr == nil && refreshedToken.Token.AccessToken != "" {
				accessToken = refreshedToken.Token.AccessToken
				// Invalidate potentially stale cached project ID & re-fetch
				newProjectID, _, loadErr := resolveCodeAssistAndTier(ctx, profileName, accessToken, !hasCachedTier, true)
				if loadErr == nil && newProjectID != "" {
					summary, err = retrieveUserQuotaSummary(ctx, accessToken, newProjectID)
				} else if loadErr != nil {
					err = loadErr
				}
			}
		}
	}

	if err == nil && summary != nil {
		if !hasGeminiQuotaGroup(summary) {
			prevEntry, _ := getCachedQuotaEntryRaw(profileName, 4*time.Hour)
			prevGeminiAt, hasPrevGemini := geminiCacheTimestamp(prevEntry)

			if reusedAt, reuse := shouldReuseRecentGemini(prevEntry, bypassFreshCache); reuse {
				merged := mergeQuotaSummaries(summary, prevEntry.Summary)
				_ = saveCachedQuotaWithGeminiTime(profileName, merged, reusedAt)
				NormalizeQuotaSummary(merged)
				return merged, nil
			}

			if cliSummary, cliErr := callCLIUsageFallback(ctx, profileName); cliErr == nil && cliSummary != nil {
				summary = mergeQuotaSummaries(summary, cliSummary)
			} else if hasPrevGemini {
				summary = mergeQuotaSummaries(summary, prevEntry.Summary)
				_ = saveCachedQuotaWithGeminiTime(profileName, summary, prevGeminiAt)
				NormalizeQuotaSummary(summary)
				return summary, nil
			}
		}
		_ = SaveCachedQuota(profileName, summary)
		return summary, nil
	}

	// 4. If CCPA failed for a non-auth reason (e.g. empty cloudaicompanionProject on individual/AICode accounts),
	// reuse recent Gemini cache within cliUsageReuseTTL before falling back to `agy usage` CLI telemetry.
	if err != nil && !isUnauthenticatedError(err) {
		if prevEntry, hasPrev := getCachedQuotaEntryRaw(profileName, 4*time.Hour); hasPrev {
			if _, reuse := shouldReuseRecentGemini(prevEntry, bypassFreshCache); reuse {
				NormalizeQuotaSummary(prevEntry.Summary)
				return prevEntry.Summary, nil
			}
		}
		if cliSummary, cliErr := callCLIUsageFallback(ctx, profileName); cliErr == nil && cliSummary != nil {
			_ = SaveCachedQuota(profileName, cliSummary)
			return cliSummary, nil
		}
	}

	// 5. Fallback to stale cached quota if API network request failed (< 4 hours)
	if err == nil || !isUnauthenticatedError(err) {
		if stale, ok := GetCachedQuota(profileName, 4*time.Hour); ok && stale != nil {
			return stale, nil
		}
	}

	if err != nil {
		return nil, fmt.Errorf("failed to retrieve user quota: %w", err)
	}

	return summary, nil
}

// CollectProfileQuotaInfo gathers email, subscription tier, config status, and quota summary for a profile.
// When skipDisabled is true and the profile is disabled, no remote API calls are issued.
func CollectProfileQuotaInfo(ctx context.Context, name string, skipDisabled bool) ProfileQuotaInfo {
	return collectProfileQuotaInfo(ctx, name, skipDisabled, false)
}

// CollectProfileQuotaInfoFresh gathers profile metadata and live quota summary, bypassing fresh cache TTLs.
func CollectProfileQuotaInfoFresh(ctx context.Context, name string, skipDisabled bool) ProfileQuotaInfo {
	return collectProfileQuotaInfo(ctx, name, skipDisabled, true)
}

func collectProfileQuotaInfo(ctx context.Context, name string, skipDisabled, fresh bool) ProfileQuotaInfo {
	cliCfg := IsCLIConfigured(name)
	ideCfg := IsIDEConfigured(name)
	cfgSum := GetConfigSummary(name)

	if skipDisabled && IsDisabled(name) {
		email, _ := GetCachedEmail(name)
		tier, _ := GetCachedTier(name, 0)
		return ProfileQuotaInfo{
			ProfileName:   name,
			Email:         email,
			Tier:          tier,
			Active:        false,
			Error:         "disabled",
			CLIConfigured: cliCfg,
			IDEConfigured: ideCfg,
			Configured:    cfgSum,
		}
	}

	var (
		summary *QuotaSummary
		err     error
	)
	if fresh {
		summary, err = FetchQuotaFresh(ctx, name)
	} else {
		summary, err = FetchQuota(ctx, name)
	}
	var email, tier string
	if err != nil && isUnauthenticatedError(err) {
		email, _ = GetCachedEmail(name)
		tier, _ = GetCachedTier(name, 0)
	} else {
		email, _ = FetchProfileEmail(ctx, name)
		tier, _ = FetchProfileTier(ctx, name)
	}
	info := ProfileQuotaInfo{
		ProfileName:   name,
		Email:         email,
		Tier:          tier,
		CLIConfigured: cliCfg,
		IDEConfigured: ideCfg,
		Configured:    cfgSum,
	}
	if err != nil {
		info.Active = false
		info.Error = err.Error()
	} else {
		info.Active = true
		info.Quota = summary
	}
	return info
}

// ModelQuotaDetails contains 5H and Weekly quota metrics for a specific model group.
type ModelQuotaDetails struct {
	Fraction5H         float64
	ResetStr5H         string
	CompactReset5H     string
	ResetTime5H        time.Time
	FractionWeekly     float64
	ResetStrWeekly     string
	CompactResetWeekly string
	ResetTimeWeekly    time.Time
	GroupName          string
}

// ExtractModelQuotaDetails extracts 5H and Weekly quota metrics from a QuotaSummary for a given model.
func ExtractModelQuotaDetails(summary *QuotaSummary, modelName string) *ModelQuotaDetails {
	if summary == nil {
		return nil
	}

	mBase, _ := SplitModelAndEffort(modelName)
	mLower := strings.ToLower(strings.TrimSpace(mBase))
	if mLower == "" {
		mLower = strings.ToLower(strings.TrimSpace(modelName))
	}

	details := &ModelQuotaDetails{
		Fraction5H:     -1.0,
		FractionWeekly: -1.0,
	}

	is3P := Is3PModel(mLower)
	isExplicitGemini := !is3P && (IsGeminiModel(mLower) || IsOrchestratorModel(mLower))

	// 1. Dynamic pass: score groups by specificity within the requested model family
	// so dedicated model groups beat generic matches and 3P vs Gemini quotas never cross-bleed.
	var matchedGroup *QuotaGroup
	bestScore := 0
	ambiguous := map[string]bool{"pro": true, "max": true, "api": true, "all": true, "new": true, "old": true}
	for i := range summary.Groups {
		group := &summary.Groups[i]
		gName := strings.ToLower(strings.TrimSpace(group.DisplayName))
		gDesc := strings.ToLower(strings.TrimSpace(group.Description))
		groupIs3P, groupIsGemini := classifyQuotaGroup(group)

		score := 0
		if mLower != "" && mLower != "auto" {
			if is3P && !groupIs3P {
				continue
			}
			if isExplicitGemini && groupIs3P {
				continue
			}

			if is3P && groupIs3P {
				score = 60
			} else if isExplicitGemini {
				if groupIsGemini {
					score = 50
					if IsOrchestratorModel(mLower) {
						if strings.Contains(mLower, "neon") && (strings.Contains(gName, "neon") || strings.Contains(gDesc, "neon")) {
							score = 60
						} else if !strings.Contains(mLower, "neon") && (strings.Contains(gName, "hydrogen") || strings.Contains(gDesc, "hydrogen")) {
							score = 60
						}
					}
				} else if !groupIs3P {
					score = 20
				}
			}

			if strings.Contains(gDesc, mLower) || strings.Contains(gName, mLower) {
				if 100 > score {
					score = 100
				}
			} else {
				words := strings.FieldsFunc(mLower, func(r rune) bool {
					return r == '-' || r == '_' || r == '.' || r == ' ' || r == '/'
				})
				for _, w := range words {
					if (len(w) >= 5 || w == "neon") && !ambiguous[w] && (strings.Contains(gDesc, w) || strings.Contains(gName, w)) {
						tokenScore := 80
						if w == "gemini" {
							tokenScore = 50
						}
						if tokenScore > score {
							score = tokenScore
						}
					}
				}
			}
		} else {
			// If no model or "auto" specified, match default Gemini group
			if groupIsGemini {
				score = 50
			}
		}

		if score > bestScore {
			bestScore = score
			matchedGroup = group
		}
	}

	// 2. Extract 5H and Weekly from matched group.
	// Fractions are consumed as stored: cached summaries are already
	// normalized at GetCachedQuota, and live fetches are trusted as-is.
	if matchedGroup != nil {
		details.GroupName = matchedGroup.DisplayName
		for _, bucket := range matchedGroup.Buckets {
			is5H, isWeekly := classifyQuotaKeyWindow(bucket.Window, bucket.DisplayName, bucket.BucketID)

			if details.Fraction5H < 0 && is5H {
				details.Fraction5H = bucket.RemainingFraction
				details.ResetTime5H = bucket.ResetTime
				details.ResetStr5H = FormatResetTime(bucket.ResetTime, bucket.RemainingFraction)
			}
			if details.FractionWeekly < 0 && isWeekly {
				details.FractionWeekly = bucket.RemainingFraction
				details.ResetTimeWeekly = bucket.ResetTime
				details.ResetStrWeekly = FormatResetTime(bucket.ResetTime, bucket.RemainingFraction)
			}
		}
	}

	groupAllowed := func(group *QuotaGroup) bool {
		groupIs3P, _ := classifyQuotaGroup(group)
		if is3P {
			return groupIs3P
		}
		if isExplicitGemini {
			return !groupIs3P
		}
		return true
	}

	// 3. Family-scoped fallbacks if a window is missing in the primary matched group
	fillMissingFromGroups := func(onlyFamily bool) {
		for i := range summary.Groups {
			group := &summary.Groups[i]
			if onlyFamily && !groupAllowed(group) {
				continue
			}
			for _, bucket := range group.Buckets {
				is5H, isWeekly := classifyQuotaKeyWindow(bucket.Window, bucket.DisplayName, bucket.BucketID)
				if details.Fraction5H < 0 && is5H {
					details.Fraction5H = bucket.RemainingFraction
					details.ResetTime5H = bucket.ResetTime
					details.ResetStr5H = FormatResetTime(bucket.ResetTime, bucket.RemainingFraction)
					if details.GroupName == "" {
						details.GroupName = group.DisplayName
					}
				}
				if details.FractionWeekly < 0 && isWeekly {
					details.FractionWeekly = bucket.RemainingFraction
					details.ResetTimeWeekly = bucket.ResetTime
					details.ResetStrWeekly = FormatResetTime(bucket.ResetTime, bucket.RemainingFraction)
					if details.GroupName == "" {
						details.GroupName = group.DisplayName
					}
				}
			}
		}
	}

	if details.Fraction5H < 0 || details.FractionWeekly < 0 {
		fillMissingFromGroups(true)
	}
	// Only fall back across families when caller gave no explicit/auto model family
	if details.Fraction5H < 0 && details.FractionWeekly < 0 && !is3P && !isExplicitGemini {
		fillMissingFromGroups(false)
	}
	// When an account reports full 100% weekly quota without a separate 5h bucket yet
	// (e.g. fresh Gemini profiles before first 5h consumption), reflect 100% 5H with no reset timer.
	if details.Fraction5H < 0 && details.FractionWeekly >= 1.0 {
		details.Fraction5H = 1.0
		details.ResetStr5H = "-"
	}

	if details.Fraction5H < 0 && details.FractionWeekly < 0 {
		return nil
	}

	details.CompactReset5H = FormatCompactResetTime(details.ResetTime5H, details.Fraction5H)
	details.CompactResetWeekly = FormatCompactResetTime(details.ResetTimeWeekly, details.FractionWeekly)

	return details
}

// GetProfileFullQuotaDetailsForModel returns both 5H and Weekly quota details matching the specified model name.
func GetProfileFullQuotaDetailsForModel(ctx context.Context, profileName, modelName string) (*ModelQuotaDetails, error) {
	return getProfileFullQuotaDetailsForModel(ctx, profileName, modelName, false)
}

// GetProfileFullQuotaDetailsForModelFresh bypasses the 45s disk cache and returns live quota details
// matching the specified model name.
func GetProfileFullQuotaDetailsForModelFresh(ctx context.Context, profileName, modelName string) (*ModelQuotaDetails, error) {
	return getProfileFullQuotaDetailsForModel(ctx, profileName, modelName, true)
}

func getProfileFullQuotaDetailsForModel(ctx context.Context, profileName, modelName string, bypassFreshCache bool) (*ModelQuotaDetails, error) {
	summary, err := fetchQuota(ctx, profileName, bypassFreshCache)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		return nil, fmt.Errorf("no quota summary available")
	}

	details := ExtractModelQuotaDetails(summary, modelName)
	if details == nil || (details.Fraction5H < 0 && details.FractionWeekly < 0) {
		return nil, fmt.Errorf("no quota bucket found in summary")
	}

	return details, nil
}

// GetProfileFullQuotaDetailsFast returns quota details from local cache immediately (0ms).
// If fresh cache (< 45s) or stale cache (< 4 hours) is available, it returns it without any network calls.
// If no cache exists, it returns (nil, false).
func GetProfileFullQuotaDetailsFast(profileName, modelName string) (*ModelQuotaDetails, bool) {
	details, _, ok := GetProfileFullQuotaDetailsFastWithTime(profileName, modelName)
	return details, ok
}

// GetProfileFullQuotaDetailsFastWithTime reads local cached quota (< 4 hours) in a single disk read
// and returns the extracted model quota details along with the cache entry's UpdatedAt timestamp.
func GetProfileFullQuotaDetailsFastWithTime(profileName, modelName string) (*ModelQuotaDetails, time.Time, bool) {
	if profileName == "" {
		return nil, time.Time{}, false
	}

	entry, ok := getCachedQuotaEntryRaw(profileName, 4*time.Hour)
	if !ok || entry == nil || entry.Summary == nil {
		return nil, time.Time{}, false
	}
	NormalizeQuotaSummary(entry.Summary)
	if details := ExtractModelQuotaDetails(entry.Summary, modelName); details != nil && (details.Fraction5H >= 0 || details.FractionWeekly >= 0) {
		return details, entry.UpdatedAt, true
	}

	return nil, time.Time{}, false
}

func loadCodeAssistWithTier(ctx context.Context, accessToken string) (string, *ProfileTierInfo, error) {
	reqBody := map[string]interface{}{
		"metadata": map[string]string{
			"ideType": "ANTIGRAVITY",
		},
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", loadCodeAssistURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", getAntigravityUserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", nil, formatHTTPError(resp.StatusCode, body)
	}

	var res struct {
		CloudaicompanionProject string          `json:"cloudaicompanionProject"`
		CurrentTier             *CodeAssistTier `json:"currentTier"`
		PaidTier                *CodeAssistTier `json:"paidTier"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", nil, err
	}

	var tierInfo *ProfileTierInfo
	if res.PaidTier != nil || res.CurrentTier != nil {
		tierInfo = &ProfileTierInfo{
			Label:     NormalizeTierLabel(res.PaidTier, res.CurrentTier),
			UpdatedAt: time.Now(),
		}
		if res.PaidTier != nil {
			tierInfo.TierID = res.PaidTier.ID
			tierInfo.TierName = res.PaidTier.Name
		}
		if res.CurrentTier != nil {
			tierInfo.CurrentTierID = res.CurrentTier.ID
			tierInfo.CurrentTierName = res.CurrentTier.Name
		}
	}

	if res.CloudaicompanionProject == "" {
		return "", tierInfo, errEmptyProjectID
	}

	return res.CloudaicompanionProject, tierInfo, nil
}

func tierLabelPriority(label string) int {
	switch label {
	case "Ultra":
		return 70
	case "Ultra Trial":
		return 65
	case "Enterprise":
		return 60
	case "Pro":
		return 50
	case "Pro Trial":
		return 45
	case "Standard":
		return 40
	case "Free":
		return 10
	default:
		if strings.TrimSpace(label) != "" {
			return 20
		}
		return 0
	}
}

// fetchAICodeLicensesTier queries the AICode fetchLicenses endpoint to resolve the
// subscription tier for unified OAuth / AICode-routed profiles when loadCodeAssist omits tier metadata.
func fetchAICodeLicensesTier(ctx context.Context, accessToken string) (*ProfileTierInfo, error) {
	if fetchLicensesURL == defaultFetchLicensesURL && loadCodeAssistURL != defaultLoadCodeAssistURL {
		return nil, fmt.Errorf("aicode fetchLicenses skipped for mocked loadCodeAssist endpoint")
	}

	req, err := http.NewRequestWithContext(ctx, "GET", fetchLicensesURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", getAntigravityUserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, formatHTTPError(resp.StatusCode, body)
	}

	var res struct {
		Licenses []struct {
			UserTier        string `json:"userTier"`
			TierDisplayName string `json:"tierDisplayName"`
		} `json:"licenses"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, err
	}

	var best *ProfileTierInfo
	bestRank := -1
	for _, lic := range res.Licenses {
		label := NormalizeTierLabel(&CodeAssistTier{
			ID:   lic.UserTier,
			Name: lic.TierDisplayName,
		}, nil)
		rank := tierLabelPriority(label)
		if label != "" && rank > bestRank {
			bestRank = rank
			best = &ProfileTierInfo{
				TierID:    strings.TrimSpace(lic.UserTier),
				TierName:  strings.TrimSpace(lic.TierDisplayName),
				Label:     label,
				UpdatedAt: time.Now(),
			}
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no valid license tier in response")
	}
	return best, nil
}

// resolveCodeAssistAndTier resolves CCPA project ID and tier via loadCodeAssist, falling back
// to AICode fetchLicenses when loadCodeAssist returns no tier metadata, and caches both on disk.
// When skipLoadIfCachedEmpty is true (used by quota fetch), a fresh negative cache of empty
// cloudaicompanionProject avoids repeating the loadCodeAssist round-trip.
func resolveCodeAssistAndTier(ctx context.Context, profileName, accessToken string, allowLicenseFallback, skipLoadIfCachedEmpty bool) (string, *ProfileTierInfo, error) {
	noProj, hasNoProj := getNoProjectCache(profileName, TierCacheTTL)
	if hasNoProj && (skipLoadIfCachedEmpty || noProj.TierOmitted) {
		if allowLicenseFallback {
			licTier, licErr := fetchAICodeLicensesTier(ctx, accessToken)
			if licErr == nil && licTier != nil {
				_ = SaveCachedTier(profileName, licTier)
				return "", licTier, errEmptyProjectID
			}
			if isUnauthenticatedError(licErr) {
				return "", nil, licErr
			}
		}
		if skipLoadIfCachedEmpty {
			return "", nil, errEmptyProjectID
		}
	}

	projectID, tierInfo, err := loadCodeAssistWithTier(ctx, accessToken)
	if errors.Is(err, errEmptyProjectID) {
		saveNoProjectCache(profileName, tierInfo == nil)
	}
	if tierInfo == nil && allowLicenseFallback && !isUnauthenticatedError(err) {
		licTier, licErr := fetchAICodeLicensesTier(ctx, accessToken)
		if licErr == nil && licTier != nil {
			tierInfo = licTier
		} else if isUnauthenticatedError(licErr) {
			err = licErr
		}
	}
	if projectID != "" {
		_ = SaveCachedProjectID(profileName, projectID)
	}
	if tierInfo != nil {
		_ = SaveCachedTier(profileName, tierInfo)
	}
	return projectID, tierInfo, err
}

func retrieveUserQuotaSummary(ctx context.Context, accessToken, projectID string) (*QuotaSummary, error) {
	url := retrieveUserQuotaSummaryURL

	reqBody := map[string]string{
		"project": projectID,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", getAntigravityUserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, formatHTTPError(resp.StatusCode, body)
	}

	var summary QuotaSummary
	if err := json.NewDecoder(resp.Body).Decode(&summary); err != nil {
		return nil, err
	}

	return &summary, nil
}

// hasExpiredResetWindow reports whether any cached bucket with <100% remaining
// has passed its reset boundary and therefore needs a live refresh.
func hasExpiredResetWindow(summary *QuotaSummary) bool {
	if summary == nil {
		return false
	}
	now := time.Now()
	for _, g := range summary.Groups {
		for _, b := range g.Buckets {
			if b.RemainingFraction >= 0 && b.RemainingFraction < 1.0 && !b.ResetTime.IsZero() && now.After(b.ResetTime) {
				return true
			}
		}
	}
	return false
}

// geminiCacheTimestamp returns the timestamp of the cached Gemini quota group
// (falling back to UpdatedAt for legacy entries) and whether entry holds one.
func geminiCacheTimestamp(entry *CachedProfileQuota) (time.Time, bool) {
	if entry == nil || entry.Summary == nil || !hasGeminiQuotaGroup(entry.Summary) {
		return time.Time{}, false
	}
	geminiAt := entry.GeminiUpdatedAt
	if geminiAt.IsZero() {
		geminiAt = entry.UpdatedAt
	}
	return geminiAt, true
}

// shouldReuseRecentGemini reports whether entry carries a fresh-enough Gemini
// quota snapshot (< cliUsageReuseTTL with no expired reset window) to avoid
// spawning `agy usage`. Returns the original Gemini timestamp when reusable.
func shouldReuseRecentGemini(entry *CachedProfileQuota, bypassFreshCache bool) (time.Time, bool) {
	if bypassFreshCache {
		return time.Time{}, false
	}
	geminiAt, ok := geminiCacheTimestamp(entry)
	if !ok || hasExpiredResetWindow(entry.Summary) {
		return time.Time{}, false
	}
	if geminiAt.IsZero() || time.Since(geminiAt) >= cliUsageReuseTTL {
		return time.Time{}, false
	}
	return geminiAt, true
}

// EffectiveRemainingFraction normalizes a stored remaining fraction against
// its reset window: once the reset time has passed, the bucket is fully
// available again, so any fraction stored from before the boundary (e.g. a
// cached snapshot served up to 4h later) is stale and must read as 100%.
func EffectiveRemainingFraction(fraction float64, resetTime time.Time) float64 {
	if fraction >= 0 && fraction < 1.0 && !resetTime.IsZero() && time.Now().After(resetTime) {
		return 1.0
	}
	return fraction
}

// FormatResetTime formats a reset timestamp into a human-readable remaining time string.
func FormatResetTime(resetTime time.Time, fraction float64) string {
	if fraction >= 1.0 || resetTime.IsZero() {
		return "-"
	}

	duration := time.Until(resetTime)
	if duration <= 0 {
		return "refreshing"
	}

	days := int(duration.Hours()) / 24
	hours := int(duration.Hours()) % 24
	minutes := int(duration.Minutes()) % 60

	if days > 0 {
		if hours > 0 {
			return fmt.Sprintf("in %dd %dh", days, hours)
		}
		return fmt.Sprintf("in %dd", days)
	}
	if hours > 0 {
		if minutes > 0 {
			return fmt.Sprintf("in %dh %dm", hours, minutes)
		}
		return fmt.Sprintf("in %dh", hours)
	}
	if minutes > 0 {
		return fmt.Sprintf("in %dm", minutes)
	}
	return "in <1m"
}

// FormatCompactResetTime formats a reset timestamp into a concise, compact remaining time string (e.g. "2h15m", "3d", "45m").
func FormatCompactResetTime(resetTime time.Time, fraction float64) string {
	if fraction >= 1.0 || resetTime.IsZero() {
		return ""
	}

	duration := time.Until(resetTime)
	if duration <= 0 {
		return "due"
	}

	days := int(duration.Hours()) / 24
	hours := int(duration.Hours()) % 24
	minutes := int(duration.Minutes()) % 60

	if days > 0 {
		if hours > 0 {
			return fmt.Sprintf("%dd%dh", days, hours)
		}
		return fmt.Sprintf("%dd", days)
	}
	if hours > 0 {
		if minutes > 0 {
			return fmt.Sprintf("%dh%02dm", hours, minutes)
		}
		return fmt.Sprintf("%dh", hours)
	}
	if minutes > 0 {
		return fmt.Sprintf("%dm", minutes)
	}
	return "<1m"
}

// ProgressBar generates a text progress bar of given width representing fraction (0.0 to 1.0).
func ProgressBar(fraction float64, width int) string {
	if fraction < 0 {
		fraction = 0
	} else if fraction > 1 {
		fraction = 1
	}
	filled := int(fraction * float64(width))
	empty := width - filled

	var bar strings.Builder
	for i := 0; i < filled; i++ {
		bar.WriteString("█")
	}
	for i := 0; i < empty; i++ {
		bar.WriteString("░")
	}
	return bar.String()
}

func resolveGroupBuckets(group *QuotaGroup) (b5h, bWeekly *QuotaBucket, isFallback5h, isFallbackWeekly bool) {
	if group == nil {
		return nil, nil, false, false
	}

	// First pass: exact match
	for i := range group.Buckets {
		b := &group.Buckets[i]
		winLower := strings.ToLower(b.Window)
		if winLower == "5h" {
			b5h = b
		} else if winLower == "weekly" {
			bWeekly = b
		}
	}

	// Second pass: semantic match across Window, DisplayName, and BucketID
	if b5h == nil || bWeekly == nil {
		for i := range group.Buckets {
			b := &group.Buckets[i]
			is5H, isWeekly := classifyQuotaKeyWindow(b.Window, b.DisplayName, b.BucketID)
			if b5h == nil && is5H {
				b5h = b
			}
			if bWeekly == nil && isWeekly {
				bWeekly = b
			}
		}
	}

	// Third pass: fallback by index
	if b5h == nil && bWeekly == nil && len(group.Buckets) > 0 {
		b5h = &group.Buckets[0]
		if len(group.Buckets) > 1 {
			bWeekly = &group.Buckets[1]
		}
	}

	// Fourth pass: only mirror a missing window when the available bucket is 100% full
	// (e.g. fresh accounts with only weekly=1.0), avoiding misleading non-100% cross-window values.
	if b5h == nil && bWeekly != nil && EffectiveRemainingFraction(bWeekly.RemainingFraction, bWeekly.ResetTime) >= 1.0 {
		b5h = bWeekly
		isFallback5h = true
	} else if bWeekly == nil && b5h != nil && EffectiveRemainingFraction(b5h.RemainingFraction, b5h.ResetTime) >= 1.0 {
		bWeekly = b5h
		isFallbackWeekly = true
	}

	return b5h, bWeekly, isFallback5h, isFallbackWeekly
}

func formatCompactQuotaCell(bucket *QuotaBucket, isFallback bool) string {
	if bucket == nil {
		return "N/A"
	}
	frac := EffectiveRemainingFraction(bucket.RemainingFraction, bucket.ResetTime)
	var pctStr string
	switch {
	case frac >= 1.0:
		pctStr = "100%"
	case frac <= 0:
		pctStr = "0%"
	case frac < 0.005:
		pctStr = "<1%"
	default:
		pct := int(frac*100 + 0.5)
		if pct >= 100 {
			pct = 99
		}
		pctStr = fmt.Sprintf("%d%%", pct)
	}

	if !isFallback {
		if resetStr := FormatCompactResetTime(bucket.ResetTime, frac); resetStr != "" {
			pctStr += " (" + resetStr + ")"
		}
	}
	return pctStr
}

func formatGroupQuotaPair(group *QuotaGroup) (string, string) {
	if group == nil {
		return "-", "-"
	}
	b5h, bWeekly, isFallback5h, isFallbackWeekly := resolveGroupBuckets(group)
	return formatCompactQuotaCell(b5h, isFallback5h), formatCompactQuotaCell(bWeekly, isFallbackWeekly)
}

func partitionProfileQuotaGroups(groups []QuotaGroup) (primaryGemini, primary3P *QuotaGroup, extra []*QuotaGroup) {
	var geminiList, thirdPartyList, otherList []*QuotaGroup
	for i := range groups {
		g := &groups[i]
		is3P, isGemini := classifyQuotaGroup(g)
		switch {
		case is3P:
			thirdPartyList = append(thirdPartyList, g)
		case isGemini:
			geminiList = append(geminiList, g)
		default:
			otherList = append(otherList, g)
		}
	}

	pickPrimary := func(list []*QuotaGroup, preferredName string) (*QuotaGroup, []*QuotaGroup) {
		if len(list) == 0 {
			return nil, nil
		}
		bestIdx := 0
		for i, g := range list {
			if strings.EqualFold(strings.TrimSpace(g.DisplayName), preferredName) {
				bestIdx = i
				break
			}
		}
		rest := make([]*QuotaGroup, 0, len(list)-1)
		for i, g := range list {
			if i != bestIdx {
				rest = append(rest, g)
			}
		}
		return list[bestIdx], rest
	}

	var restGemini, rest3P []*QuotaGroup
	primaryGemini, restGemini = pickPrimary(geminiList, "Gemini Models")
	primary3P, rest3P = pickPrimary(thirdPartyList, "Claude and GPT models")
	extra = append(extra, restGemini...)
	extra = append(extra, rest3P...)
	extra = append(extra, otherList...)
	return primaryGemini, primary3P, extra
}

// RenderQuotaTable renders a compact tabular view of profile quota information with remaining reset times.
func RenderQuotaTable(w io.Writer, results []ProfileQuotaInfo, currentProfile string, priorities map[string]int) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROFILE\tTIER\tGEMINI 5H\tGEMINI WK\tCLAUDE/GPT 5H\tCLAUDE/GPT WK")

	disabledMap, _ := GetAllDisabled()

	for _, res := range results {
		pName := res.ProfileName
		if pName == currentProfile {
			pName += " (default)"
		}
		isDisabled := disabledMap[res.ProfileName]
		if isDisabled {
			pName += " [disabled]"
		}

		tierStr := res.Tier
		if tierStr == "" {
			if cachedTier, ok := GetCachedTier(res.ProfileName, 0); ok && cachedTier != "" {
				tierStr = cachedTier
			} else {
				tierStr = "-"
			}
		}

		if !res.Active {
			if isDisabled && res.Error == "disabled" {
				fmt.Fprintf(tw, "%s\t%s\tDisabled\t-\t-\t-\n", pName, tierStr)
			} else {
				errStr := res.Error
				if errStr == "" {
					errStr = "Inactive or not logged in"
				}
				// Place error text in the final non-tab-terminated column so all rows stay in one aligned block
				// without widening preceding quota columns.
				fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t[!] Error: %s\n", pName, tierStr, errStr)
			}
			continue
		}

		if res.Quota == nil || len(res.Quota.Groups) == 0 {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t[!] No quota info\n", pName, tierStr)
			continue
		}

		primaryGemini, primary3P, extraGroups := partitionProfileQuotaGroups(res.Quota.Groups)
		gem5h, gemWk := formatGroupQuotaPair(primaryGemini)
		tp5h, tpWk := formatGroupQuotaPair(primary3P)

		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			pName, tierStr, gem5h, gemWk, tp5h, tpWk)

		for _, eg := range extraGroups {
			ex5h, exWk := formatGroupQuotaPair(eg)
			is3P, _ := classifyQuotaGroup(eg)
			if is3P {
				fmt.Fprintf(tw, "  └ %s\t\t-\t-\t%s\t%s\n", eg.DisplayName, ex5h, exWk)
			} else {
				fmt.Fprintf(tw, "  └ %s\t\t%s\t%s\t-\t-\n", eg.DisplayName, ex5h, exWk)
			}
		}
	}

	tw.Flush()
}

// DetectDuplicateTokens scans all profiles and returns a map of profile names that share duplicate OAuth tokens.
func DetectDuplicateTokens() (map[string][]string, error) {
	profiles, err := List()
	if err != nil {
		return nil, err
	}

	fpMap := make(map[string][]string) // fingerprint -> []profileName
	for _, p := range profiles {
		if IsAuto(p) {
			continue
		}
		tok, err := ReadToken(p)
		if err == nil && tok != nil {
			fp := calculateTokenFingerprint(tok)
			if fp != "" {
				fpMap[fp] = append(fpMap[fp], p)
			}
		}
	}

	duplicates := make(map[string][]string)
	for _, pList := range fpMap {
		if len(pList) > 1 {
			for _, p := range pList {
				duplicates[p] = pList
			}
		}
	}

	return duplicates, nil
}
