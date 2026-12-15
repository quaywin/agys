package commit

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/quaywin/agys/pkg/fsutil"
	"github.com/quaywin/agys/pkg/profile"
)

const (
	MaxDiffBytesForPrompt  = 16000 // 16 KB total limit for compact prompt context
	MaxPerFileDiffBytes    = 3000  // 3 KB limit per file
	DefaultCommitModel     = "gpt-oss-120b-medium"
	DefaultCommitEffort    = "low"
	defaultAgyPrintTimeout = 45 * time.Second
	fallbackAttemptTimeout = 30 * time.Second
)

// CommitCheckResult holds the parsed output from agy code review and commit message generation.
type CommitCheckResult struct {
	CheckSummary  string
	CommitMessage string
}

func newGitCmd(repoDir string, args ...string) *exec.Cmd {
	c := exec.Command("git", args...)
	c.Env = profile.GetGitEnv()
	if repoDir != "" {
		c.Dir = repoDir
	}
	return c
}

// IsGitRepository checks whether the target directory is inside a git repository.
func IsGitRepository(repoDir string) bool {
	output, err := newGitCmd(repoDir, "rev-parse", "--is-inside-work-tree").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(output)) == "true"
}

// StageTrackedFiles stages modified and deleted tracked files (equivalent to git add -u).
func StageTrackedFiles(repoDir string) error {
	output, err := newGitCmd(repoDir, "add", "-u").CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to stage files (git add -u): %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// StageAllFiles stages all changes including new untracked files (equivalent to git add -A).
func StageAllFiles(repoDir string) error {
	output, err := newGitCmd(repoDir, "add", "-A").CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to stage all files (git add -A): %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// GetStagedFiles returns a list of relative file paths currently staged in git.
func GetStagedFiles(repoDir string) ([]string, error) {
	output, err := newGitCmd(repoDir, "diff", "--cached", "--name-only").Output()
	if err != nil {
		return nil, fmt.Errorf("failed to get staged file list: %w", err)
	}

	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	var files []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return files, nil
}

// GetStagedNameStatus returns a map of staged file paths to their Git status (Added, Modified, Deleted, Renamed).
func GetStagedNameStatus(repoDir string) (map[string]string, error) {
	output, err := newGitCmd(repoDir, "diff", "--cached", "--name-status").Output()
	if err != nil {
		return nil, fmt.Errorf("failed to get staged name status: %w", err)
	}

	res := make(map[string]string)
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) >= 2 {
			statusCode := parts[0]
			filePath := parts[len(parts)-1]
			switch {
			case strings.HasPrefix(statusCode, "A"):
				res[filePath] = "Added"
			case strings.HasPrefix(statusCode, "M"):
				res[filePath] = "Modified"
			case strings.HasPrefix(statusCode, "D"):
				res[filePath] = "Deleted"
			case strings.HasPrefix(statusCode, "R"):
				res[filePath] = fmt.Sprintf("Renamed from %s", parts[1])
			default:
				res[filePath] = "Modified"
			}
		}
	}
	return res, nil
}

// GetCompactStagedDiff returns a compact git diff with 1 context line (-U1) and ignored whitespace (-w).
func GetCompactStagedDiff(repoDir string) (string, error) {
	output, err := newGitCmd(repoDir, "diff", "--cached", "-U1", "-w", "--no-color").Output()
	if err != nil {
		return GetStagedDiff(repoDir)
	}
	return string(output), nil
}

// GetStagedDiff returns the raw git diff of all staged changes.
func GetStagedDiff(repoDir string) (string, error) {
	output, err := newGitCmd(repoDir, "diff", "--cached").Output()
	if err != nil {
		return "", fmt.Errorf("failed to get staged diff: %w", err)
	}
	return string(output), nil
}

// GetStagedDiffStat returns the high-level git diff --stat summary of staged changes.
func GetStagedDiffStat(repoDir string) (string, error) {
	output, err := newGitCmd(repoDir, "diff", "--cached", "--stat").Output()
	if err != nil {
		return "", fmt.Errorf("failed to get staged diff stat: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// ExecuteGitCommit executes `git commit -m <message>` in repoDir.
func ExecuteGitCommit(repoDir string, commitMessage string) error {
	c := newGitCmd(repoDir, "commit", "-m", commitMessage)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Stdin = os.Stdin

	if err := c.Run(); err != nil {
		return fmt.Errorf("git commit failed: %w", err)
	}
	return nil
}

// GetCurrentBranch returns the active git branch name.
func GetCurrentBranch(repoDir string) (string, error) {
	output, err := newGitCmd(repoDir, "branch", "--show-current").Output()
	if err != nil {
		return "", fmt.Errorf("failed to get current branch: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// ExecuteGitPush pushes committed changes to the current remote branch.
func ExecuteGitPush(repoDir string) error {
	branch, _ := GetCurrentBranch(repoDir)

	var stderrBuf bytes.Buffer
	c := newGitCmd(repoDir, "push")
	c.Stdout = os.Stdout
	c.Stderr = &stderrBuf
	c.Stdin = os.Stdin

	err := c.Run()
	if err != nil {
		errStr := stderrBuf.String()
		if errStr != "" {
			fmt.Fprint(os.Stderr, errStr)
		}

		// Handle missing upstream branch automatically (e.g. git push -u origin <branch>)
		if branch != "" && (strings.Contains(errStr, "has no upstream branch") || strings.Contains(errStr, "set-upstream")) {
			fmt.Fprintf(os.Stderr, "[agys] Setting upstream and pushing to origin %s...\n", branch)
			setUpstreamCmd := newGitCmd(repoDir, "push", "-u", "origin", branch)
			setUpstreamCmd.Stdout = os.Stdout
			setUpstreamCmd.Stderr = os.Stderr
			setUpstreamCmd.Stdin = os.Stdin
			return setUpstreamCmd.Run()
		}
		return fmt.Errorf("git push failed: %w", err)
	}

	return nil
}

// IsIgnoredOrLockFile returns true if the file is a lockfile, minified asset, binary, or auto-generated output.
func IsIgnoredOrLockFile(filename string) bool {
	base := filepath.Base(filename)
	baseLower := strings.ToLower(base)

	lockFiles := map[string]bool{
		"package-lock.json": true,
		"yarn.lock":         true,
		"pnpm-lock.yaml":    true,
		"bun.lockb":         true,
		"go.sum":            true,
		"cargo.lock":        true,
		"poetry.lock":       true,
		"pipfile.lock":      true,
		"composer.lock":     true,
		"mix.lock":          true,
		"flake.lock":        true,
	}
	if lockFiles[baseLower] {
		return true
	}

	ignoredExts := []string{
		".min.js", ".min.css", ".map", ".svg", ".png", ".jpg",
		".jpeg", ".gif", ".ico", ".wasm", ".pdf", ".zip", ".gz", ".tar",
		".exe", ".dll", ".so", ".dylib", ".o", ".a",
	}
	for _, ext := range ignoredExts {
		if strings.HasSuffix(baseLower, ext) {
			return true
		}
	}

	cleanPath := filepath.ToSlash(filename)
	ignoredDirs := []string{"/vendor/", "/dist/", "/build/", "/.next/", "/node_modules/"}
	for _, dir := range ignoredDirs {
		if strings.Contains("/"+cleanPath, dir) {
			return true
		}
	}

	return false
}

// splitGitDiff splits raw git diff into per-file diff blocks.
func splitGitDiff(rawDiff string) []string {
	rawDiff = strings.TrimSpace(rawDiff)
	if rawDiff == "" {
		return nil
	}
	if !strings.HasPrefix(rawDiff, "diff --git ") {
		return []string{rawDiff}
	}

	parts := strings.Split(rawDiff, "diff --git ")
	var fileDiffs []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			fileDiffs = append(fileDiffs, "diff --git "+p)
		}
	}
	return fileDiffs
}

// extractFilePathFromDiffHeader attempts to parse the relative file path from a diff --git header.
func extractFilePathFromDiffHeader(fileDiff string) string {
	lines := strings.Split(fileDiff, "\n")
	if len(lines) == 0 {
		return ""
	}
	header := lines[0]
	if strings.HasPrefix(header, "diff --git ") {
		parts := strings.Fields(header)
		if len(parts) >= 4 {
			bPath := parts[3]
			if strings.HasPrefix(bPath, "b/") {
				return bPath[2:]
			}
			return bPath
		}
	}
	return ""
}

// FormatCompactDiffForPrompt formats high-signal staged changes summary for the AI prompt.
func FormatCompactDiffForPrompt(stagedFiles []string, nameStatus map[string]string, diffStat string, compactDiff string) string {
	var sb strings.Builder
	sb.WriteString("Staged File Actions:\n")
	for _, f := range stagedFiles {
		status := "Modified"
		if nameStatus != nil {
			if s, ok := nameStatus[f]; ok {
				status = s
			}
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s", status, f))
		if IsIgnoredOrLockFile(f) {
			sb.WriteString(" (lockfile/asset - diff omitted)")
		}
		sb.WriteString("\n")
	}

	if strings.TrimSpace(diffStat) != "" {
		sb.WriteString("\nGit Diff Stat:\n")
		sb.WriteString(strings.TrimSpace(diffStat))
		sb.WriteString("\n")
	}

	sb.WriteString("\nCompact Code Changes:\n")

	if strings.TrimSpace(compactDiff) == "" {
		sb.WriteString("(No code changes available)\n")
		return sb.String()
	}

	fileDiffs := splitGitDiff(compactDiff)
	totalBytes := sb.Len()

	for _, fileDiff := range fileDiffs {
		filePath := extractFilePathFromDiffHeader(fileDiff)
		if filePath != "" && IsIgnoredOrLockFile(filePath) {
			sb.WriteString(fmt.Sprintf("\n--- %s ---\n[Lockfile / asset diff omitted]\n", filePath))
			continue
		}

		// Filter noise lines (index ..., --- a/..., +++ b/...)
		lines := strings.Split(fileDiff, "\n")
		var compactLines []string
		for _, l := range lines {
			if strings.HasPrefix(l, "index ") || strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ") {
				continue
			}
			compactLines = append(compactLines, l)
		}
		formattedFileDiff := strings.Join(compactLines, "\n")

		if len(formattedFileDiff) > MaxPerFileDiffBytes {
			formattedFileDiff = formattedFileDiff[:MaxPerFileDiffBytes] + fmt.Sprintf("\n... [Diff for %s truncated: first %d bytes shown] ...\n", filePath, MaxPerFileDiffBytes)
		}

		if totalBytes+len(formattedFileDiff) > MaxDiffBytesForPrompt {
			rem := MaxDiffBytesForPrompt - totalBytes
			if rem > 150 {
				sb.WriteString(formattedFileDiff[:rem])
				sb.WriteString("\n... [Overall diff truncated due to prompt size limit] ...\n")
			} else {
				sb.WriteString("\n... [Overall diff truncated due to prompt size limit] ...\n")
			}
			break
		}

		sb.WriteString(formattedFileDiff)
		sb.WriteString("\n\n")
		totalBytes = sb.Len()
	}

	return sb.String()
}

// CleanTerminalMarkdown strips markdown symbols, LaTeX math expressions, and formatting artifacts for clean CLI and Git log display.
func CleanTerminalMarkdown(text string) string {
	if text == "" {
		return ""
	}

	// 1. Replace LaTeX arrows and math symbols
	text = strings.ReplaceAll(text, `$\rightarrow$`, "->")
	text = strings.ReplaceAll(text, `$\to$`, "->")
	text = strings.ReplaceAll(text, `\rightarrow`, "->")
	text = strings.ReplaceAll(text, `\to`, "->")
	text = strings.ReplaceAll(text, `$\leftarrow$`, "<-")
	text = strings.ReplaceAll(text, `\leftarrow`, "<-")
	text = strings.ReplaceAll(text, `$\Rightarrow$`, "=>")
	text = strings.ReplaceAll(text, `\Rightarrow`, "=>")
	text = strings.ReplaceAll(text, `$\leftrightarrow$`, "<->")
	text = strings.ReplaceAll(text, `\leftrightarrow`, "<->")

	// 2. Remove remaining inline math $...$ wrappers
	mathRegex := regexp.MustCompile(`\$([^\$\n]+)\$`)
	text = mathRegex.ReplaceAllString(text, "$1")

	// 3. Remove bold / italic markdown markers (**text**, *text*, __text__, _text_)
	boldRegex := regexp.MustCompile(`\*\*([^*]+)\*\*`)
	text = boldRegex.ReplaceAllString(text, "$1")

	boldUnderscoreRegex := regexp.MustCompile(`__([^_]+)__`)
	text = boldUnderscoreRegex.ReplaceAllString(text, "$1")

	// 4. Clean up inline backticks around words (e.g. `Indicators` -> Indicators)
	backtickRegex := regexp.MustCompile("`([^`\n]+)`")
	text = backtickRegex.ReplaceAllString(text, "$1")

	// 5. Remove markdown code fences if any
	text = strings.ReplaceAll(text, "```", "")

	// 6. Clean up line by line
	lines := strings.Split(text, "\n")
	var cleanedLines []string
	for _, l := range lines {
		trimmed := strings.TrimRight(l, " \t\r")
		cleanedLines = append(cleanedLines, trimmed)
	}

	return strings.TrimSpace(strings.Join(cleanedLines, "\n"))
}

// ParseCommitCheckResult extracts CHECK_SUMMARY and COMMIT_MESSAGE from agy prompt output.
func ParseCommitCheckResult(output string, userProvidedMessage string) CommitCheckResult {
	cleaned := strings.TrimSpace(output)
	result := CommitCheckResult{
		CommitMessage: strings.TrimSpace(userProvidedMessage),
	}

	// 1. Try extracting CHECK_SUMMARY
	summaryRegex := regexp.MustCompile(`(?i)(?:\*\*|\#\#\s*)?CHECK_SUMMARY:?\s*\*?\*?\s*\n?([\s\S]*?)(?:(?:\*\*|\#\#\s*)?COMMIT_MESSAGE:?|$)`)
	if match := summaryRegex.FindStringSubmatch(cleaned); len(match) > 1 {
		result.CheckSummary = CleanTerminalMarkdown(match[1])
	}

	// 2. Try extracting COMMIT_MESSAGE if user didn't explicitly provide one
	if result.CommitMessage == "" {
		msgRegex := regexp.MustCompile(`(?i)(?:\*\*|\#\#\s*)?COMMIT_MESSAGE:?\s*\*?\*?\s*\n?([\s\S]*?)$`)
		if match := msgRegex.FindStringSubmatch(cleaned); len(match) > 1 {
			msgBlock := strings.TrimSpace(match[1])
			msgCleaned := CleanTerminalMarkdown(msgBlock)

			lines := strings.Split(msgCleaned, "\n")
			var filteredLines []string
			for _, line := range lines {
				tLine := strings.TrimSpace(line)
				tLine = strings.Trim(tLine, "`\"'")
				if strings.HasPrefix(strings.ToLower(tLine), "check_summary") {
					continue
				}
				filteredLines = append(filteredLines, tLine)
			}

			fullMsg := strings.TrimSpace(strings.Join(filteredLines, "\n"))
			if fullMsg != "" {
				result.CommitMessage = fullMsg
			}
		}
	}

	// Fallback parsing if headers weren't found
	if result.CommitMessage == "" {
		lines := strings.Split(cleaned, "\n")
		convRegex := regexp.MustCompile(`(?i)^(feat|fix|refactor|docs|style|test|chore|build|ci|perf)(\(.*\))?: .+`)

		for i := len(lines) - 1; i >= 0; i-- {
			line := strings.TrimSpace(lines[i])
			line = CleanTerminalMarkdown(line)
			line = strings.Trim(line, "`\"'*")
			if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
				line = strings.TrimSpace(line[2:])
			}
			if convRegex.MatchString(line) {
				result.CommitMessage = line
				break
			}
		}

		if result.CommitMessage == "" {
			for i := len(lines) - 1; i >= 0; i-- {
				line := strings.TrimSpace(lines[i])
				line = CleanTerminalMarkdown(line)
				if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "*") && !strings.HasPrefix(line, "`") {
					result.CommitMessage = strings.Trim(line, "\"`'")
					break
				}
			}
		}
	}

	if result.CheckSummary == "" {
		if idx := strings.Index(cleaned, "COMMIT_MESSAGE:"); idx > 0 {
			result.CheckSummary = CleanTerminalMarkdown(cleaned[:idx])
		} else {
			result.CheckSummary = "Clean - No issues reported."
		}
	}

	return result
}

// ExecAgyPrompt runs `agy -p "<prompt>"` non-interactively under the target profile environment.
func ExecAgyPrompt(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
	_ = profile.SyncTrustedWorkspaces()

	hasTimeout := false
	for _, a := range extraArgs {
		if strings.HasPrefix(a, "--print-timeout") {
			hasTimeout = true
			break
		}
	}

	args := []string{"-p", prompt, "--dangerously-skip-permissions", "--disable-slash-commands"}
	if !hasTimeout {
		printTimeout := defaultAgyPrintTimeout
		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline) - 2*time.Second
			if rem >= 5*time.Second && rem < printTimeout {
				printTimeout = rem
			}
		}
		args = append(args, fmt.Sprintf("--print-timeout=%ds", int(printTimeout.Seconds())))
	}
	if len(extraArgs) > 0 {
		args = append(args, extraArgs...)
	}

	execCmd := profile.BuildCmdContext(ctx, profileDir, args...)

	// Strictly isolate internal agy executions from Herdr hooks and pane sessions
	isolatedEnv := make([]string, 0, len(execCmd.Env)+1)
	for _, envVar := range execCmd.Env {
		if strings.HasPrefix(envVar, "HERDR_PANE_ID=") || strings.HasPrefix(envVar, "HERDR_SOCKET_PATH=") {
			continue
		}
		isolatedEnv = append(isolatedEnv, envVar)
	}
	isolatedEnv = append(isolatedEnv, "AGYS_INTERNAL_EXEC=1")
	execCmd.Env = isolatedEnv

	// Keep the OAuth token refreshed in the background so future agy launches reuse
	// the existing authorization instead of re-authorizing at startup.
	profile.ArmTokenKeepAlive(filepath.Base(profileDir))

	var stdoutBuf, stderrBuf bytes.Buffer
	execCmd.Stdout = &stdoutBuf
	execCmd.Stderr = &stderrBuf
	execCmd.Stdin = nil

	var expectedRefreshToken string
	baseName := filepath.Base(profileDir)
	if initTok, readErr := profile.ReadToken(baseName); readErr == nil && initTok != nil {
		expectedRefreshToken = initTok.Token.RefreshToken
	}

	startedAt := time.Now()
	err := execCmd.Run()
	profile.SyncKeychainTokenToDisk(profileDir, expectedRefreshToken)

	outStr := stdoutBuf.String()
	if err != nil {
		errStr := strings.TrimSpace(stderrBuf.String())
		logHint := extractAgyLogFailureHint(profileDir, startedAt)
		if errStr != "" {
			if idx := strings.Index(strings.ToLower(errStr), "error:"); idx != -1 {
				errorPart := strings.TrimSpace(errStr[idx:])
				if lineEnd := strings.Index(errorPart, "\n"); lineEnd != -1 {
					errorPart = strings.TrimSpace(errorPart[:lineEnd])
				}
				if logHint != "" && !strings.Contains(strings.ToLower(errorPart), strings.ToLower(logHint)) {
					return outStr, fmt.Errorf("agy execution failed: %w (%s; %s)", err, errorPart, logHint)
				}
				return outStr, fmt.Errorf("agy execution failed: %w (%s)", err, errorPart)
			}
			if logHint != "" {
				return outStr, fmt.Errorf("agy execution failed: %w (%s; %s)", err, errStr, logHint)
			}
			return outStr, fmt.Errorf("agy execution failed: %w (%s)", err, errStr)
		}
		if logHint != "" {
			return outStr, fmt.Errorf("agy execution failed: %w (%s)", err, logHint)
		}
		return outStr, fmt.Errorf("agy execution failed: %w", err)
	}

	return outStr, nil
}

func extractAgyLogFailureHint(profileDir string, startedAt time.Time) string {
	if profileDir == "" {
		return ""
	}
	logPath := filepath.Join(profileDir, ".gemini", "antigravity-cli", "cli.log")
	info, err := os.Stat(logPath)
	if err != nil || info.ModTime().Before(startedAt.Add(-2*time.Second)) {
		return ""
	}
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	const maxTailBytes int64 = 16 * 1024
	offset := int64(0)
	if info.Size() > maxTailBytes {
		offset = info.Size() - maxTailBytes
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return ""
	}
	var tail bytes.Buffer
	if _, err := tail.ReadFrom(f); err != nil {
		return ""
	}

	lines := strings.Split(tail.String(), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if !strings.Contains(lower, "no capacity available") &&
			!strings.Contains(lower, "resource_exhausted") &&
			!strings.Contains(lower, "code 503") &&
			!strings.Contains(lower, "http 503") &&
			!strings.Contains(lower, "http 429") {
			continue
		}
		if idx := strings.Index(line, "No capacity available"); idx != -1 {
			msg := strings.TrimSuffix(line[idx:], ")")
			if cut := strings.Index(msg, "), retrying in"); cut != -1 {
				msg = msg[:cut]
			}
			if cut := strings.Index(msg, ": UNAVAILABLE"); cut != -1 {
				msg = msg[:cut]
			}
			return strings.TrimSpace(msg)
		}
		if idx := strings.Index(line, "] "); idx != -1 {
			return strings.TrimSpace(line[idx+2:])
		}
		return line
	}
	return ""
}

// ResolveDefaultCommitModel returns DefaultCommitModel if gpt-oss-120b is available in discovered models,
// falling back immediately to the latest discovered Gemini model when gpt-oss-120b is absent in agy.
func ResolveDefaultCommitModel() string {
	defaultBase, _ := profile.SplitModelAndEffort(DefaultCommitModel)
	if dm := profile.GetOrRefreshModels(); dm != nil && len(dm.AllModels) > 0 {
		if profile.ContainsModelCaseInsensitive(dm.AllModels, DefaultCommitModel) ||
			(defaultBase != "" && profile.ContainsModelCaseInsensitive(dm.AllModels, defaultBase)) {
			return DefaultCommitModel
		}
		if latest := profile.GetLatestGeminiModel(); latest != "" {
			return latest
		}
	}
	return DefaultCommitModel
}

// BuildCommitCheckArgs builds `--model` and `--effort` arguments for agy commit checks safely,
// preferring gpt-oss-120b-medium when available (or latest discovered Gemini model otherwise),
// resolving aliases, skipping effort injection for non-effort or variant-suffixed models, and clamping unsupported efforts.
func BuildCommitCheckArgs(model string, effort string) []string {
	if model == "" {
		model = ResolveDefaultCommitModel()
	} else if resolvedAlias := profile.ResolveModelAlias(model); resolvedAlias != "" {
		model = resolvedAlias
	}

	baseModel, embeddedEffort := profile.SplitModelAndEffort(model)
	explicitEffort := strings.ToLower(strings.TrimSpace(effort))

	var extraArgs []string
	if model != "" {
		extraArgs = append(extraArgs, "--model", model)
	}
	if explicitEffort != "" {
		if profile.ModelSupportsEffort(baseModel) {
			extraArgs = append(extraArgs, "--effort", explicitEffort)
		}
	} else if embeddedEffort == "" && profile.ModelSupportsEffort(baseModel) {
		extraArgs = append(extraArgs, "--effort", profile.ClampEffortForModel(baseModel, DefaultCommitEffort))
	}
	return extraArgs
}

var (
	execAgyPromptFunc        = ExecAgyPrompt
	discoverCommitModelsFunc = profile.DiscoverLatestModels
)

func isEffortUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "--effort") && strings.Contains(msg, "is not supported for model")
}

func isInvalidModelSelectionError(err error) bool {
	if err == nil || isEffortUnsupportedError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalid model selection") ||
		strings.Contains(msg, "is not recognized as a known model")
}

func appendModelAttempts(attempts []commitAttemptSpec, targetModel, explicitEffort string) []commitAttemptSpec {
	attempts = append(attempts, commitAttemptSpec{model: targetModel, effort: explicitEffort})
	for _, altEff := range buildEffortFallbackLevels(targetModel, explicitEffort) {
		attempts = append(attempts, commitAttemptSpec{model: targetModel, effort: altEff, capacityOnly: true})
	}
	return attempts
}

func stripEffortArg(args []string) ([]string, bool) {
	stripped := make([]string, 0, len(args))
	removed := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--effort" {
			removed = true
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if strings.HasPrefix(args[i], "--effort=") {
			removed = true
			continue
		}
		stripped = append(stripped, args[i])
	}
	return stripped, removed
}

func isCapacityOrTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "print timeout") ||
		strings.Contains(msg, "no capacity available") ||
		strings.Contains(msg, "code 503") ||
		strings.Contains(msg, "http 503") ||
		strings.Contains(msg, "unavailable") ||
		strings.Contains(msg, "resource_exhausted") ||
		strings.Contains(msg, "429")
}

func buildEffortFallbackLevels(model, explicitEffort string) []string {
	if strings.TrimSpace(explicitEffort) != "" || model == "" {
		return nil
	}
	base, embedded := profile.SplitModelAndEffort(model)
	if embedded != "" || !profile.ModelSupportsEffort(base) {
		return nil
	}
	supported := profile.GetSupportedEfforts(base)
	supportedSet := make(map[string]bool, len(supported))
	for _, s := range supported {
		supportedSet[s] = true
	}
	var levels []string
	for _, candidate := range []string{"medium", "high"} {
		if candidate != DefaultCommitEffort && (len(supported) == 0 || supportedSet[candidate]) {
			levels = append(levels, candidate)
		}
	}
	return levels
}

type commitAttemptSpec struct {
	model        string
	effort       string
	capacityOnly bool
}

func extractModelFlagValue(args []string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--model" {
			return args[i+1]
		}
	}
	return ""
}

func execCommitPromptWithEffortFallback(ctx context.Context, profileDir string, prompt string, args []string, explicitEffort string) (string, error) {
	outStr, err := execAgyPromptFunc(ctx, profileDir, prompt, args...)
	if err != nil && strings.TrimSpace(explicitEffort) == "" && ctx.Err() == nil && isEffortUnsupportedError(err) {
		if strippedArgs, removed := stripEffortArg(args); removed {
			return execAgyPromptFunc(ctx, profileDir, prompt, strippedArgs...)
		}
	}
	return outStr, err
}

// RunAgyCommitCheck performs the AI review and/or commit message generation using the specified profile.
func RunAgyCommitCheck(ctx context.Context, profileDir string, stagedFiles []string, diffContent string, diffStat string, userMsg string, noCheck bool, model string, effort string, customPrompt string) (*CommitCheckResult, error) {
	defer CleanInternalCommitSessions(profileDir)

	nameStatus, _ := GetStagedNameStatus("")
	diffFormatted := FormatCompactDiffForPrompt(stagedFiles, nameStatus, diffStat, diffContent)

	var promptBuilder strings.Builder
	promptBuilder.WriteString("[AGYS_INTERNAL_COMMIT_CHECK] You are an expert software developer and Git assistant.\n")
	promptBuilder.WriteString("Formatting rules:\n")
	promptBuilder.WriteString("- Output in clean plain text suitable for terminal and git log.\n")
	promptBuilder.WriteString("- Do NOT use LaTeX math syntax (e.g. use '->' instead of '$\\rightarrow$').\n")
	promptBuilder.WriteString("- Do NOT use markdown bold tags like **bold** in bullet points.\n\n")

	if noCheck {
		promptBuilder.WriteString("Generate a Conventional Commit message based on the staged changes.\n")
		promptBuilder.WriteString("Commit message structure:\n")
		promptBuilder.WriteString("- Line 1: Concise Conventional Commit title (< 72 chars, e.g. feat(scope): title).\n")
		promptBuilder.WriteString("- If changes touch multiple files or complex logic: add a blank line followed by 2-4 concise bullet points detailing key changes.\n")
		promptBuilder.WriteString("- If changes are small/simple: output only the single-line commit title.\n\n")
		promptBuilder.WriteString(diffFormatted)
		if customPrompt != "" {
			promptBuilder.WriteString("\n\nAdditional user instructions: ")
			promptBuilder.WriteString(customPrompt)
		}
		promptBuilder.WriteString("\n\nOutput strictly in this format:\n")
		promptBuilder.WriteString("COMMIT_MESSAGE:\n<conventional commit title>\n\n- <bullet point 1>\n- <bullet point 2>\n")
	} else if userMsg != "" {
		promptBuilder.WriteString(fmt.Sprintf("The user wants to commit with message: %q.\n\n", userMsg))
		promptBuilder.WriteString(diffFormatted)
		promptBuilder.WriteString("\n\nReview the staged changes for any potential bugs, secrets, API keys, or syntax errors.\n")
		promptBuilder.WriteString("Output strictly in this format:\n")
		promptBuilder.WriteString("CHECK_SUMMARY:\n- <bullet point notes or 'Clean - No issues found'>\n")
	} else {
		promptBuilder.WriteString("Analyze the staged changes, perform a code review check, and generate a Conventional Commit message.\n")
		promptBuilder.WriteString("Commit message structure:\n")
		promptBuilder.WriteString("- Line 1: Concise Conventional Commit title (< 72 chars, e.g. feat(scope): title).\n")
		promptBuilder.WriteString("- If changes touch multiple files or complex logic: add a blank line followed by 2-4 concise bullet points detailing key changes.\n")
		promptBuilder.WriteString("- If changes are small/simple: output only the single-line commit title.\n\n")
		promptBuilder.WriteString(diffFormatted)
		if customPrompt != "" {
			promptBuilder.WriteString("\n\nAdditional user instructions: ")
			promptBuilder.WriteString(customPrompt)
		}
		promptBuilder.WriteString("\n\nOutput strictly in this format:\n")
		promptBuilder.WriteString("CHECK_SUMMARY:\n- <bullet point notes or 'Clean - No issues found'>\n\n")
		promptBuilder.WriteString("COMMIT_MESSAGE:\n<conventional commit title>\n\n- <bullet point 1>\n- <bullet point 2>\n")
	}

	primaryArgs := BuildCommitCheckArgs(model, effort)
	usedModel := extractModelFlagValue(primaryArgs)

	attempts := appendModelAttempts(nil, usedModel, effort)
	if strings.TrimSpace(model) == "" {
		if fallbackModel := profile.GetLatestGeminiModel(); fallbackModel != "" && fallbackModel != usedModel {
			attempts = appendModelAttempts(attempts, fallbackModel, effort)
		}
	}

	prompt := promptBuilder.String()
	var firstErr error
	var lastOut string
	var lastErr error

	for idx := 0; idx < len(attempts); idx++ {
		spec := attempts[idx]
		if idx > 0 {
			if ctx.Err() != nil {
				break
			}
			if spec.capacityOnly && !isCapacityOrTimeoutError(lastErr) {
				continue
			}
			label := spec.model
			if spec.effort != "" {
				label += " --effort " + spec.effort
			}
			fmt.Fprintf(os.Stderr, "[agys] Commit check failed (%v); falling back to %s...\n", lastErr, label)
		}

		var args []string
		if idx == 0 {
			args = append([]string(nil), primaryArgs...)
		} else {
			args = BuildCommitCheckArgs(spec.model, spec.effort)
		}
		if idx < len(attempts)-1 {
			args = append(args, fmt.Sprintf("--print-timeout=%ds", int(fallbackAttemptTimeout.Seconds())))
		}

		outStr, err := execCommitPromptWithEffortFallback(ctx, profileDir, prompt, args, spec.effort)
		if err == nil {
			res := ParseCommitCheckResult(outStr, userMsg)
			return &res, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		lastErr = err
		lastOut = outStr

		// If the primary auto-selected model was rejected by agy (e.g., server-side model deprecation
		// before local cache TTL expired), force-refresh discovered models and reroute fallback.
		if idx == 0 && strings.TrimSpace(model) == "" && ctx.Err() == nil && isInvalidModelSelectionError(err) {
			if fresh, refreshErr := discoverCommitModelsFunc(); refreshErr == nil && fresh != nil {
				freshModel := ResolveDefaultCommitModel()
				if freshModel == "" || freshModel == usedModel {
					freshModel = profile.GetLatestGeminiModel()
				}
				if freshModel != "" && freshModel != usedModel {
					attempts = appendModelAttempts(attempts[:1], freshModel, effort)
				}
			}
		}
	}

	if firstErr != nil && lastErr != nil && firstErr != lastErr {
		return nil, fmt.Errorf("%w (fallback failed: %v)", firstErr, lastErr)
	}
	if strings.TrimSpace(lastOut) == "" {
		return nil, firstErr
	}
	return nil, fmt.Errorf("%w (output: %s)", firstErr, strings.TrimSpace(lastOut))
}

// ContainsSecurityRisk inspects the code review summary for indicators of leaked secrets, credentials, or critical vulnerabilities.
func ContainsSecurityRisk(summary string) bool {
	s := strings.ToLower(summary)
	if s == "" || strings.Contains(s, "clean - no issues") || strings.Contains(s, "no issues reported") || strings.Contains(s, "no issues found") {
		return false
	}
	riskIndicators := []string{
		"api key", "apikey", "private key", "secret", "password", "credential",
		"token", "hardcoded", "leak", "security risk", "vulnerability",
	}
	for _, ind := range riskIndicators {
		if strings.Contains(s, ind) {
			return true
		}
	}
	return false
}

// CleanInternalCommitSessions removes temporary brain session directories and history entries created by internal commit checks.
func CleanInternalCommitSessions(profileDir string) {
	if profileDir == "" {
		return
	}

	// 1. Clean brain directories
	for _, brainDir := range profile.GetProfileBrainDirs(profileDir) {
		entries, err := os.ReadDir(brainDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			convDir := filepath.Join(brainDir, entry.Name())
			tPath := filepath.Join(convDir, ".system_generated", "logs", "transcript.jsonl")
			f, err := os.Open(tPath)
			if err != nil {
				continue
			}
			buf := make([]byte, 2048)
			n, _ := f.Read(buf)
			_ = f.Close()
			if bytes.Contains(buf[:n], []byte("[AGYS_INTERNAL_COMMIT_CHECK]")) {
				_ = os.RemoveAll(convDir)
			}
		}
	}

	// 2. Clean history.jsonl
	for _, subDir := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
		hPath := filepath.Join(profileDir, ".gemini", subDir, "history.jsonl")
		data, err := os.ReadFile(hPath)
		if err != nil || len(data) == 0 {
			continue
		}
		if !bytes.Contains(data, []byte("[AGYS_INTERNAL_COMMIT_CHECK]")) {
			continue
		}

		var cleanLines [][]byte
		scanner := bufio.NewScanner(bytes.NewReader(data))
		buf := make([]byte, 128*1024)
		scanner.Buffer(buf, 1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if !bytes.Contains(line, []byte("[AGYS_INTERNAL_COMMIT_CHECK]")) {
				cleanLines = append(cleanLines, append([]byte(nil), line...))
			}
		}
		if err := scanner.Err(); err == nil {
			var newContent bytes.Buffer
			for _, l := range cleanLines {
				newContent.Write(l)
				newContent.WriteByte('\n')
			}
			_ = fsutil.WriteFileAtomic(hPath, newContent.Bytes(), 0600)
		}
	}
}
