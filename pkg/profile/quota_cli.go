package profile

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cliUsageSubprocessTimeout = 10 * time.Second
	cliUsageFailCooldown      = 60 * time.Second
)

type cliUsageCall struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	finished bool
	summary  *QuotaSummary
	err      error
}

var (
	cliUsageMu           sync.Mutex
	cliUsageInFlight     = make(map[string]*cliUsageCall)
	cliUsageLastFail     = make(map[string]time.Time)
	cliUsageSem          = make(chan struct{}, 4)
	cliUsageFallbackFunc func(ctx context.Context, profileName string) (*QuotaSummary, error)
)

var (
	reANSICSI    = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	reMultiSpace = regexp.MustCompile(`\s{2,}`)
)

func getCLIUsageFallbackHook() func(ctx context.Context, profileName string) (*QuotaSummary, error) {
	cliUsageMu.Lock()
	defer cliUsageMu.Unlock()
	return cliUsageFallbackFunc
}

func setCLIUsageFallbackForTest(fn func(ctx context.Context, profileName string) (*QuotaSummary, error)) func() {
	cliUsageMu.Lock()
	prev := cliUsageFallbackFunc
	cliUsageFallbackFunc = fn
	cliUsageMu.Unlock()
	return func() {
		cliUsageMu.Lock()
		cliUsageFallbackFunc = prev
		cliUsageMu.Unlock()
	}
}

func callCLIUsageFallback(ctx context.Context, profileName string) (*QuotaSummary, error) {
	if profileName == "" || os.Getenv("AGYS_DISABLE_CLI_USAGE_FALLBACK") == "1" {
		return nil, fmt.Errorf("CLI usage fallback disabled")
	}

	hook := getCLIUsageFallbackHook()
	if hook == nil && (loadCodeAssistURL != defaultLoadCodeAssistURL || retrieveUserQuotaSummaryURL != defaultRetrieveUserQuotaSummaryURL || fetchLicensesURL != defaultFetchLicensesURL) {
		// Unit tests that override CCPA HTTP URLs should not accidentally invoke real `agy` unless they also mock the fallback.
		return nil, fmt.Errorf("CLI usage fallback skipped for mocked HTTP endpoint")
	}

	sfKey := profileName
	if agysDir, err := GetAgysDir(); err == nil && agysDir != "" {
		sfKey = agysDir + ":" + profileName
	}

	cliUsageMu.Lock()
	if hook == nil {
		if lastFail, ok := cliUsageLastFail[sfKey]; ok && time.Since(lastFail) < cliUsageFailCooldown {
			cliUsageMu.Unlock()
			return nil, fmt.Errorf("CLI usage fallback in cooldown after recent failure")
		}
	}
	call, exists := cliUsageInFlight[sfKey]
	if !exists {
		runCtx, cancel := context.WithTimeout(context.Background(), cliUsageSubprocessTimeout)
		call = &cliUsageCall{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		cliUsageInFlight[sfKey] = call
		cliUsageMu.Unlock()

		go func() {
			defer close(call.done)
			defer cancel()

			var summary *QuotaSummary
			var runErr error

			select {
			case cliUsageSem <- struct{}{}:
				runner := hook
				if runner == nil {
					runner = fetchQuotaViaAgyUsage
				}
				summary, runErr = runner(runCtx, profileName)
				<-cliUsageSem
			case <-runCtx.Done():
				runErr = runCtx.Err()
			}

			cliUsageMu.Lock()
			call.summary = summary
			call.err = runErr
			call.finished = true
			if cliUsageInFlight[sfKey] == call {
				delete(cliUsageInFlight, sfKey)
			}
			if hook == nil {
				if runErr == nil && summary != nil {
					delete(cliUsageLastFail, sfKey)
				} else if runErr != nil && (call.waiters > 0 || runCtx.Err() == context.DeadlineExceeded) {
					cliUsageLastFail[sfKey] = time.Now()
				}
			}
			cliUsageMu.Unlock()
		}()
	} else {
		call.waiters++
		cliUsageMu.Unlock()
	}

	var outSummary *QuotaSummary
	var outErr error
	select {
	case <-call.done:
		outSummary = cloneQuotaSummary(call.summary)
		outErr = call.err
	case <-ctx.Done():
		outErr = ctx.Err()
	}

	cliUsageMu.Lock()
	call.waiters--
	if call.waiters <= 0 && !call.finished && call.cancel != nil {
		call.cancel()
	}
	cliUsageMu.Unlock()

	return outSummary, outErr
}

// prepareIsolatedAgyUsageHome creates a temporary HOME/GEMINI_DIR containing only
// the profile's OAuth tokens, unified session markers, and minimal state files,
// with empty mcp_config.json, hooks.json, and settings.json so `agy usage` never
// spawns stdio/HTTP MCP servers, runs hooks, or pollutes profile logs.
func prepareIsolatedAgyUsageHome(profileDir string) (string, func(), error) {
	tmpHome, err := os.MkdirTemp("", "agys-usage-*")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create isolated usage dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpHome) }

	dirs := []string{
		filepath.Join(tmpHome, ".gemini", "config"),
		filepath.Join(tmpHome, ".gemini", "antigravity-cli"),
		filepath.Join(tmpHome, ".gemini", "antigravity"),
		filepath.Join(tmpHome, ".gemini", "antigravity-ide"),
		filepath.Join(tmpHome, ".config"),
		filepath.Join(tmpHome, ".local", "share"),
		filepath.Join(tmpHome, ".cache"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0700); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("failed to create isolated subdir %q: %w", d, err)
		}
	}

	emptyFiles := map[string][]byte{
		filepath.Join(tmpHome, ".gemini", "config", "mcp_config.json"):        []byte("{\"mcpServers\":{}}\n"),
		filepath.Join(tmpHome, ".gemini", "config", "hooks.json"):             []byte("{}\n"),
		filepath.Join(tmpHome, ".gemini", "antigravity-cli", "settings.json"): []byte("{}\n"),
	}
	for path, content := range emptyFiles {
		if err := os.WriteFile(path, content, 0600); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("failed to write isolated config %q: %w", path, err)
		}
	}

	var candidates []string
	candidates = append(candidates, GetTokenFilePaths(profileDir)...)
	candidates = append(candidates, GetUnifiedSessionMarkerPaths(profileDir)...)
	for _, rel := range []string{
		filepath.Join(".gemini", "installation_id"),
		filepath.Join(".gemini", "antigravity_state.pbtxt"),
		filepath.Join(".gemini", "jetski_state.pbtxt"),
		filepath.Join(".gemini", "antigravity-cli", "installation_id"),
		filepath.Join(".gemini", "antigravity-cli", "antigravity_state.pbtxt"),
		filepath.Join(".gemini", "antigravity-cli", "jetski_state.pbtxt"),
	} {
		candidates = append(candidates, filepath.Join(profileDir, rel))
	}

	for _, src := range candidates {
		rel, err := filepath.Rel(profileDir, src)
		if err != nil {
			continue
		}
		if err := copyFileIfExists(src, filepath.Join(tmpHome, rel), 0600); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("failed to copy %q into isolated usage dir: %w", rel, err)
		}
	}

	return tmpHome, cleanup, nil
}

func copyFileIfExists(src, dst string, mode os.FileMode) error {
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	return os.WriteFile(dst, data, mode)
}

func buildAgyUsageEnv(profileName, profileDir, tmpHome, realUserHome string) []string {
	envMap := map[string]string{
		"AGYS_PROFILE":                     profileName,
		"AGYS_REAL_HOME":                   realUserHome,
		"HOME":                             tmpHome,
		"USERPROFILE":                      tmpHome,
		"GEMINI_DIR":                       filepath.Join(tmpHome, ".gemini"),
		"GEMINI_CLI_DIR":                   filepath.Join(tmpHome, ".gemini", "antigravity-cli"),
		"ANTIGRAVITY_DIR":                  filepath.Join(tmpHome, ".gemini", "antigravity-cli"),
		"XDG_CONFIG_HOME":                  filepath.Join(tmpHome, ".config"),
		"XDG_DATA_HOME":                    filepath.Join(tmpHome, ".local", "share"),
		"XDG_CACHE_HOME":                   filepath.Join(tmpHome, ".cache"),
		"NO_COLOR":                         "1",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
		"AGYS_INTERNAL_EXEC":               "1",
		"AGYS_NO_KEEPALIVE":                "1",
		"AGYS_NO_PROFILE_SWITCH":           "1",
		"AGYS_NO_STATUSLINE":               "1",
		"AGYS_SKIP_KEYCHAIN":               "1",
		"PATH":                             SanitizeProfilePath(os.Getenv("PATH"), realUserHome, profileDir),
	}
	return stripHerdrSwitchEnv(SanitizeAgyEnv(os.Environ(), envMap))
}

// fetchQuotaViaAgyUsage runs `agy usage` inside an isolated temporary HOME/GEMINI_DIR
// without MCP servers, hooks, plugins, or macOS Keychain access, so AICode-routed Pro
// accounts and accounts without a CCPA project still report full Gemini 5h/Weekly quotas.
func fetchQuotaViaAgyUsage(ctx context.Context, profileName string) (*QuotaSummary, error) {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, err
	}
	_ = SyncAllTokenLocations(profileDir)
	tmpHome, cleanup, err := prepareIsolatedAgyUsageHome(profileDir)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	realUserHome, _ := GetRealUserHome()

	agyPath := GetAgyPath()
	cmd := exec.CommandContext(ctx, agyPath, "usage")
	cmd.Dir = tmpHome
	cmd.Stdin = nil

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = buildAgyUsageEnv(profileName, profileDir, tmpHome, realUserHome)

	if runErr := cmd.Run(); runErr != nil {
		return nil, fmt.Errorf("agy usage failed for profile %q: %w", profileName, runErr)
	}

	summary := ParseAgyUsageOutput(stdout.String())
	if summary == nil || len(summary.Groups) == 0 {
		return nil, fmt.Errorf("agy usage returned no parseable quota rows for profile %q", profileName)
	}
	return summary, nil
}

// ParseAgyUsageOutput parses non-TTY TSV or aligned text output from `agy usage` into a QuotaSummary.
func ParseAgyUsageOutput(raw string) *QuotaSummary {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	cleaned := reANSICSI.ReplaceAllString(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")

	lines := strings.Split(cleaned, "\n")
	var groups []QuotaGroup
	groupIdxByName := make(map[string]int)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.EqualFold(trimmed, "Quota:") || strings.Contains(trimmed, "Fetching usage") {
			continue
		}

		var fields []string
		if strings.Contains(trimmed, "\t") {
			fields = strings.Split(trimmed, "\t")
		} else {
			fields = reMultiSpace.Split(trimmed, -1)
		}
		if len(fields) < 3 {
			continue
		}

		groupName := strings.TrimSpace(fields[0])
		bucketLabel := strings.TrimSpace(fields[1])
		pctRaw := strings.TrimSpace(fields[2])
		var resetRaw string
		if len(fields) >= 4 {
			resetRaw = strings.TrimSpace(fields[3])
		}

		if groupName == "" || bucketLabel == "" || !strings.Contains(pctRaw, "%") {
			continue
		}
		pctStr := strings.TrimSpace(strings.TrimSuffix(pctRaw, "%"))
		var frac float64
		if strings.HasPrefix(pctStr, "<") {
			subVal, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(pctStr, "<")), 64)
			if err != nil || subVal > 1.0 {
				continue
			}
			frac = 0.0
		} else {
			pctVal, err := strconv.ParseFloat(pctStr, 64)
			if err != nil {
				continue
			}
			frac = pctVal / 100.0
			if frac < 0 {
				frac = 0
			} else if frac > 1 {
				frac = 1
			}
		}

		is5H, isWeekly := classifyQuotaKeyWindow(bucketLabel)
		if !is5H && !isWeekly {
			continue
		}

		tempGroup := QuotaGroup{DisplayName: groupName}
		is3P, isGemini := classifyQuotaGroup(&tempGroup)
		prefix := "quota"
		if is3P {
			prefix = "3p"
		} else if isGemini {
			prefix = "gemini"
		}

		window := "5h"
		bucketID := prefix + "-5h"
		if isWeekly {
			window = "weekly"
			bucketID = prefix + "-weekly"
		}

		resetTime := parseAgyUsageResetTime(resetRaw)
		bucket := QuotaBucket{
			BucketID:          bucketID,
			DisplayName:       bucketLabel,
			Window:            window,
			ResetTime:         resetTime,
			RemainingFraction: frac,
		}

		key := strings.ToLower(groupName)
		idx, exists := groupIdxByName[key]
		if !exists {
			groups = append(groups, QuotaGroup{DisplayName: groupName})
			idx = len(groups) - 1
			groupIdxByName[key] = idx
		}
		groups[idx].Buckets = append(groups[idx].Buckets, bucket)
	}

	if len(groups) == 0 {
		return nil
	}
	return &QuotaSummary{Groups: groups}
}

func parseAgyUsageResetTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04 -07:00",
		"2006-01-02 15:04 -0700",
		"2006-01-02 15:04 -07",
		"2006-01-02 15:04:05 -07:00",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05 -07",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func hasGeminiQuotaGroup(summary *QuotaSummary) bool {
	if summary == nil {
		return false
	}
	for i := range summary.Groups {
		g := &summary.Groups[i]
		if len(g.Buckets) == 0 {
			continue
		}
		is3P, isGemini := classifyQuotaGroup(g)
		if !is3P && isGemini {
			return true
		}
	}
	return false
}

func cloneQuotaSummary(src *QuotaSummary) *QuotaSummary {
	if src == nil {
		return nil
	}
	cp := &QuotaSummary{
		Description: src.Description,
		Groups:      make([]QuotaGroup, len(src.Groups)),
	}
	for i, g := range src.Groups {
		cpG := QuotaGroup{
			DisplayName: g.DisplayName,
			Description: g.Description,
			Buckets:     make([]QuotaBucket, len(g.Buckets)),
		}
		copy(cpG.Buckets, g.Buckets)
		cp.Groups[i] = cpG
	}
	return cp
}

// mergeQuotaSummaries merges supplemental quota groups and missing 5h/weekly buckets into primary
// without overwriting existing buckets from primary. Missing Gemini groups are prepended first.
func mergeQuotaSummaries(primary, supplemental *QuotaSummary) *QuotaSummary {
	if primary == nil {
		return cloneQuotaSummary(supplemental)
	}
	merged := cloneQuotaSummary(primary)
	if supplemental == nil {
		return merged
	}
	if merged.Description == "" {
		merged.Description = supplemental.Description
	}

	findMatchingGroup := func(supGroup *QuotaGroup) int {
		sup3P, supGemini := classifyQuotaGroup(supGroup)
		for i := range merged.Groups {
			g := &merged.Groups[i]
			if strings.EqualFold(strings.TrimSpace(g.DisplayName), strings.TrimSpace(supGroup.DisplayName)) {
				return i
			}
			g3P, gGemini := classifyQuotaGroup(g)
			if sup3P == g3P && supGemini == gGemini && (sup3P || supGemini) {
				return i
			}
		}
		return -1
	}

	var prependGemini []QuotaGroup
	for i := range supplemental.Groups {
		supGroup := &supplemental.Groups[i]
		if len(supGroup.Buckets) == 0 {
			continue
		}
		targetIdx := findMatchingGroup(supGroup)
		if targetIdx >= 0 {
			dst := &merged.Groups[targetIdx]
			var has5H, hasWeekly bool
			for _, b := range dst.Buckets {
				b5h, bwk := classifyQuotaKeyWindow(b.Window, b.DisplayName, b.BucketID)
				if b5h {
					has5H = true
				}
				if bwk {
					hasWeekly = true
				}
			}
			for _, sb := range supGroup.Buckets {
				s5h, swk := classifyQuotaKeyWindow(sb.Window, sb.DisplayName, sb.BucketID)
				if (s5h && !has5H) || (swk && !hasWeekly) {
					dst.Buckets = append(dst.Buckets, sb)
					if s5h {
						has5H = true
					}
					if swk {
						hasWeekly = true
					}
				}
			}
			continue
		}

		clonedGroup := QuotaGroup{
			DisplayName: supGroup.DisplayName,
			Description: supGroup.Description,
			Buckets:     append([]QuotaBucket(nil), supGroup.Buckets...),
		}
		sup3P, supGemini := classifyQuotaGroup(supGroup)
		if !sup3P && supGemini {
			prependGemini = append(prependGemini, clonedGroup)
		} else {
			merged.Groups = append(merged.Groups, clonedGroup)
		}
	}

	if len(prependGemini) > 0 {
		merged.Groups = append(prependGemini, merged.Groups...)
	}
	return merged
}
